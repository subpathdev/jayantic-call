// Package mcpclient implements the call domain's ToolBackend port with a Streamable HTTP MCP client
// (the official Go SDK, github.com/modelcontextprotocol/go-sdk).
//
// How a request says who it is for depends on the endpoint's Auth. CallerToken (ADR-0033) sends the
// person's own login token, which the gateway validates; the adapter keeps one MCP session per call,
// so the session of one call can only ever send that call's token. ServiceKey (ADR-0032) sends the
// service's own gateway key and the person's subject in a header, with one session per person. The
// tool list is the same for everybody and is cached per endpoint.
package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// Config is the settings of one endpoint (plain settings, kept: New validates them).
type Config struct {
	// URL is the MCP endpoint, for example https://mcp.home.subpath.de/shopping/mcp.
	URL string
	// Auth says how a request is authenticated: CallerToken or ServiceKey.
	Auth Auth
	// ConnectTimeout bounds opening a session (default 5 s).
	ConnectTimeout time.Duration
	// ListTTL is how long the tool list is cached (default 10 min).
	ListTTL time.Duration
	// IdleTTL closes a person's session after this long without a call (default 10 min; shorter than
	// the server's own session timeout); MaxSessions bounds the open sessions (default 16).
	IdleTTL     time.Duration
	MaxSessions int
}

// Backend is a ToolBackend that holds open sessions and must be closed.
type Backend interface {
	call.ToolBackend
	io.Closer
}

// New returns the backend of one endpoint. It connects on first use, not here, so the service
// starts when the tool server is down.
func New(cfg Config, clk call.Clock) (Backend, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("mcpclient: endpoint %q must be an http or https URL", cfg.URL)
	}
	if cfg.Auth == nil {
		return nil, errors.New("mcpclient: an authentication is required")
	}
	if err := cfg.Auth.check(u); err != nil {
		return nil, err
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 5 * time.Second
	}
	if cfg.ListTTL <= 0 {
		cfg.ListTTL = 10 * time.Minute
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = 10 * time.Minute
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = 16
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 4
	tr.IdleConnTimeout = 30 * time.Second
	return &backend{cfg: cfg, clk: clk, base: tr, sessions: map[any]*session{}}, nil
}

type backend struct {
	cfg  Config
	clk  call.Clock
	base http.RoundTripper

	mu       sync.Mutex
	sessions map[any]*session // by Auth.sessionKey
	specs    []call.ToolSpec
	listedAt time.Time
}

type session struct {
	cs   *mcp.ClientSession
	used time.Time
}

// session returns the caller's open session, connecting if there is none. It holds the lock
// while connecting, which is fine for a household and keeps two calls from opening two sessions.
func (b *backend) session(ctx context.Context, caller call.Caller) (*mcp.ClientSession, error) {
	key := b.cfg.Auth.sessionKey(caller)
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clk.Now()
	b.evict(now)
	if s := b.sessions[key]; s != nil {
		s.used = now
		return s.cs, nil
	}
	if len(b.sessions) >= b.cfg.MaxSessions {
		b.dropOldest()
	}
	cctx, cancel := context.WithTimeout(ctx, b.cfg.ConnectTimeout)
	defer cancel()
	hc := &http.Client{
		Transport: b.cfg.Auth.transport(b.base, caller),
		// A redirect would take the credential to an address that was not configured.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "jayantic-call", Version: "1"}, nil)
	cs, err := client.Connect(cctx, &mcp.StreamableClientTransport{
		Endpoint: b.cfg.URL, HTTPClient: hc, MaxRetries: -1, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, unavailable(err)
	}
	b.sessions[key] = &session{cs: cs, used: now}
	return cs, nil
}

// evict closes sessions that were not used for IdleTTL. Callers hold b.mu.
func (b *backend) evict(now time.Time) {
	for key, s := range b.sessions {
		if now.Sub(s.used) > b.cfg.IdleTTL {
			delete(b.sessions, key)
			go func(cs *mcp.ClientSession) { _ = cs.Close() }(s.cs)
		}
	}
}

func (b *backend) dropOldest() {
	var oldest any
	var at time.Time
	for key, s := range b.sessions {
		if at.IsZero() || s.used.Before(at) {
			oldest, at = key, s.used
		}
	}
	if s := b.sessions[oldest]; s != nil {
		delete(b.sessions, oldest)
		go func(cs *mcp.ClientSession) { _ = cs.Close() }(s.cs)
	}
}

// forget drops a session that failed, so the next call opens a fresh one.
func (b *backend) forget(caller call.Caller, cs *mcp.ClientSession) {
	key := b.cfg.Auth.sessionKey(caller)
	b.mu.Lock()
	if s := b.sessions[key]; s != nil && s.cs == cs {
		delete(b.sessions, key)
	}
	b.mu.Unlock()
	go func() { _ = cs.Close() }()
}

func (b *backend) List(ctx context.Context, caller call.Caller) ([]call.ToolSpec, error) {
	b.mu.Lock()
	if b.specs != nil && b.clk.Now().Sub(b.listedAt) < b.cfg.ListTTL {
		specs := b.specs
		b.mu.Unlock()
		return specs, nil
	}
	b.mu.Unlock()

	var specs []call.ToolSpec
	err := b.withSession(ctx, caller, func(cs *mcp.ClientSession) error {
		specs = specs[:0]
		for t, err := range cs.Tools(ctx, nil) {
			if err != nil {
				return err
			}
			name, perr := call.ParseToolName(t.Name)
			if perr != nil {
				continue // a name the service cannot represent is never offered
			}
			schema, merr := json.Marshal(t.InputSchema)
			if merr != nil || len(schema) == 0 || string(schema) == "null" {
				schema = []byte(`{"type":"object"}`)
			}
			specs = append(specs, call.ToolSpec{Name: name, Description: t.Description, Schema: schema})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.specs, b.listedAt = append([]call.ToolSpec{}, specs...), b.clk.Now()
	b.mu.Unlock()
	return specs, nil
}

func (b *backend) Call(ctx context.Context, caller call.Caller, name call.ToolName, args call.ToolArgs) (call.ToolResult, error) {
	var res *mcp.CallToolResult
	err := b.withSession(ctx, caller, func(cs *mcp.ClientSession) (err error) {
		res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: name.String(), Arguments: json.RawMessage(args.JSON())})
		return err
	})
	var rpcErr *jsonrpc.Error
	switch {
	case errors.As(err, &rpcErr):
		// The server understood the request and refused it (for example arguments that do not fit
		// its schema): that is a tool error the model can read, not an outage.
		return call.NewToolResult("Fehler: "+short(rpcErr.Message), true), nil
	case err != nil:
		return call.ToolResult{}, err
	}
	return call.NewToolResult(resultText(res), res.IsError), nil
}

// withSession runs f on the person's session. A failure that is not the caller's own cancel or
// timeout and not the server's answer drops the session, and the call is tried once more on a fresh
// one (a server that restarted forgets its sessions).
func (b *backend) withSession(ctx context.Context, caller call.Caller, f func(*mcp.ClientSession) error) error {
	if caller == nil || caller.Subject().IsZero() {
		return unavailable(errors.New("no caller"))
	}
	// Checked before the session is touched: the SDK reports a request that could not be sent as if
	// the server had answered, and the session would be kept although it may be unusable.
	if err := b.cfg.Auth.ready(caller); err != nil {
		return unavailable(err)
	}
	for attempt := 0; ; attempt++ {
		cs, err := b.session(ctx, caller)
		if err != nil {
			return err
		}
		err = f(cs)
		if err == nil || ctx.Err() != nil {
			return err
		}
		var rpcErr *jsonrpc.Error
		if errors.As(err, &rpcErr) {
			return err
		}
		b.forget(caller, cs)
		if attempt == 1 {
			return unavailable(err)
		}
	}
}

func (b *backend) Close() error {
	b.mu.Lock()
	sessions := b.sessions
	b.sessions = map[any]*session{}
	b.mu.Unlock()
	for _, s := range sessions {
		_ = s.cs.Close()
	}
	return nil
}

// resultText is the text content of a result; without any, the structured content as JSON.
func resultText(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok && t.Text != "" {
			parts = append(parts, t.Text)
		}
	}
	if len(parts) == 0 && res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			return string(b)
		}
	}
	return strings.Join(parts, "\n")
}

func unavailable(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("%w: %s", call.ErrToolUnavailable, short(err.Error()))
}

func short(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}
