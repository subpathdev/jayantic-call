// Package upstream reaches the speech and model backends over HTTP. A request is made as the person
// of the call (their own login token, ADR-0034), or with a fixed API key read from a file if the
// service was given one.
package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// Key is a backend API key. It prints redacted, so it cannot land in a log by accident.
type Key struct{ s string }

// ParseKey rejects blank keys and keys with white space or control characters.
func ParseKey(s string) (Key, error) {
	if s == "" {
		return Key{}, errors.New("upstream: empty API key")
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return Key{}, errors.New("upstream: API key contains white space or a control character")
		}
	}
	return Key{s: s}, nil
}

// LoadKey reads the key from a file (white space around it is ignored). The error never holds the key.
func LoadKey(path string) (Key, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Key{}, fmt.Errorf("upstream: read key file: %w", err)
	}
	return ParseKey(strings.TrimSpace(string(b)))
}

// String is always "Key(redacted)".
func (Key) String() string { return "Key(redacted)" }

// GoString is always "Key(redacted)".
func (Key) GoString() string { return "Key(redacted)" }

// IsZero reports whether k was not made by ParseKey.
func (k Key) IsZero() bool { return k.s == "" }

// Reveal returns the key text for the code that compares it (the development validator).
func (k Key) Reveal() string { return k.s }

// Upstream makes requests to one backend.
type Upstream interface {
	// NewRequest builds a request for a path such as "/v1/audio/speech".
	NewRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error)
	// Do sends it. A non-2xx status becomes an error holding the first bytes of the body.
	Do(req *http.Request) (*http.Response, error)
}

// New returns an Upstream for a base URL such as https://ollama.home.subpath.de or
// http://voice-router:8080. With a Key, every request carries it. With the zero Key, a request
// carries the login token of the caller in its context (call.WithCaller), but only to https or to
// this machine: the token is the person. Redirects are not followed. Connections are kept open
// between requests, but idle ones are closed after 30 s: an open idle connection to the GPU box's
// waker counts as busy there.
func New(base string, key Key) (Upstream, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("upstream: base URL %q must be an http or https URL", base)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 8
	tr.IdleConnTimeout = 30 * time.Second
	ip := net.ParseIP(u.Hostname())
	private := u.Scheme == "https" || u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	c := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &up{base: strings.TrimRight(u.String(), "/"), key: key, tokens: private, c: c}, nil
}

type up struct {
	base string
	key  Key
	// tokens says whether login tokens may be sent to base.
	tokens bool
	c      *http.Client
}

func (g *up) NewRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, body)
	if err != nil {
		return nil, err
	}
	if bearer := g.bearer(ctx); bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return req, nil
}

// bearer is the credential of a request made under ctx: the key, else the caller's token if there is
// a valid one and it may be sent, else nothing.
func (g *up) bearer(ctx context.Context) string {
	if !g.key.IsZero() {
		return g.key.s
	}
	c, ok := call.CallerFrom(ctx)
	if !ok || !g.tokens {
		return ""
	}
	token, ok := c.Token()
	if !ok {
		return ""
	}
	return token.Reveal()
}

func (g *up) Do(req *http.Request) (*http.Response, error) {
	secret := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	resp, err := g.c.Do(req)
	if err != nil {
		return nil, redact(err, secret)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		body := strings.TrimSpace(string(b))
		if secret != "" {
			body = strings.ReplaceAll(body, secret, "(redacted)")
		}
		return nil, &StatusError{Code: resp.StatusCode, text: fmt.Sprintf("%s %s: %s: %s", req.Method, req.URL.Path, resp.Status, body)}
	}
	return resp, nil
}

// redact keeps the credential out of an error text.
func redact(err error, secret string) error {
	if secret != "" && strings.Contains(err.Error(), secret) {
		return errors.New("request failed (details hidden: they contained the credential)")
	}
	return err
}

// StatusError is a non-2xx answer of a backend.
type StatusError struct {
	Code int
	text string
}

func (e *StatusError) Error() string { return e.text }

// StatusCode is the HTTP status of the answer.
func (e *StatusError) StatusCode() int { return e.Code }

// Retryable reports whether repeating an idempotent request may help: the gateway or a backend
// failed (502, 503, 504) or the connection broke (a pooled connection that the other side had
// already closed). A cancelled or timed-out request is not retryable.
func Retryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code == http.StatusBadGateway || se.Code == http.StatusServiceUnavailable || se.Code == http.StatusGatewayTimeout
	}
	return true // a transport error: the request never completed
}
