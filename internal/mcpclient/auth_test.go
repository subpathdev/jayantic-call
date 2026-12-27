package mcpclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
)

type request struct{ auth, subject, session string }

// tokenServer records the credential of every request.
type tokenServer struct {
	*httptest.Server
	mu  sync.Mutex
	got []request
}

func newTokenServer(t *testing.T) *tokenServer {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "echo"}, func(context.Context, *mcp.CallToolRequest, echoIn) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	f := &tokenServer{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.got = append(f.got, request{r.Header.Get("Authorization"), r.Header.Get("X-Authenticated-Subject"), r.Header.Get("Mcp-Session-Id")})
		f.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

// take returns what arrived since the last take.
func (f *tokenServer) take() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.got
	f.got = nil
	return got
}

func liveCaller(t *testing.T, clk call.Clock, token string, expires time.Time) (call.LiveCaller, func(string, time.Time)) {
	t.Helper()
	identity := func(token string, expires time.Time) call.Identity {
		tok, err := call.ParseToken(token)
		if err != nil {
			t.Fatal(err)
		}
		who := calltest.Caller("jan").Subject()
		id, err := call.NewIdentity(who, expires, call.ForwardToken(tok))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	c, err := call.NewCaller(identity(token, expires), clk)
	if err != nil {
		t.Fatal(err)
	}
	return c, func(token string, expires time.Time) {
		if err := c.Renew(identity(token, expires)); err != nil {
			t.Fatal(err)
		}
	}
}

func authorizations(rs []request) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.auth)
	}
	return slices.Compact(slices.Sorted(slices.Values(out)))
}

func TestCallerTokenFollowsTheCall(t *testing.T) {
	srv := newTokenServer(t)
	b := newBackend(t, srv.URL, func(c *Config) { c.Auth = CallerToken() })
	later := time.Now().Add(time.Hour)
	first, renew := liveCaller(t, realClock{}, "token-one", later)
	second, _ := liveCaller(t, realClock{}, "token-other-call", later)
	echo := func(who call.Caller) error {
		_, err := b.Call(context.Background(), who, name(t, "echo"), args(t, `{"text":"x"}`))
		return err
	}

	if err := echo(first); err != nil {
		t.Fatal(err)
	}
	got := srv.take()
	if a := authorizations(got); !slices.Equal(a, []string{"Bearer token-one"}) {
		t.Fatalf("first call sent %v", a)
	}
	session := got[len(got)-1].session
	for _, r := range got {
		if r.subject != "" {
			t.Fatalf("a subject header was sent: the gateway sets it from the token")
		}
	}

	renew("token-two", later)
	if err := echo(first); err != nil {
		t.Fatal(err)
	}
	got = srv.take()
	if a := authorizations(got); !slices.Equal(a, []string{"Bearer token-two"}) || got[0].session != session {
		t.Fatalf("after a renewal: %v, same session %v", a, got[0].session == session)
	}

	// The same person in another call: its own session with its own token.
	if err := echo(second); err != nil {
		t.Fatal(err)
	}
	got = srv.take()
	if a := authorizations(got); !slices.Equal(a, []string{"Bearer token-other-call"}) || got[len(got)-1].session == session {
		t.Fatalf("another call used %v", a)
	}

	renew("token-old", time.Now().Add(-time.Second))
	if err := echo(first); !errors.Is(err, call.ErrToolUnavailable) {
		t.Fatalf("expired token: %v", err)
	}
	if got = srv.take(); len(got) != 0 {
		t.Fatalf("%d requests were sent with an expired token", len(got))
	}
}

func TestNoTokenSendsNothing(t *testing.T) {
	srv := newTokenServer(t)
	b := newBackend(t, srv.URL, func(c *Config) { c.Auth = CallerToken() })
	_, err := b.List(context.Background(), calltest.Caller("jan"))
	if !errors.Is(err, call.ErrToolUnavailable) || len(srv.take()) != 0 {
		t.Fatalf("err %v", err)
	}
}

func TestCallerTokenDoesNotFollowARedirect(t *testing.T) {
	other := newTokenServer(t)
	redirect := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	t.Cleanup(redirect.Close)
	b := newBackend(t, redirect.URL, func(c *Config) { c.Auth = CallerToken() })
	who, _ := liveCaller(t, realClock{}, "token-one", time.Now().Add(time.Hour))
	if _, err := b.List(context.Background(), who); err == nil {
		t.Fatal("expected an error")
	}
	if got := other.take(); len(got) != 0 {
		t.Fatalf("the redirect target got %d requests", len(got))
	}
}

func TestCallerTokenNeedsHTTPS(t *testing.T) {
	for url, ok := range map[string]bool{
		"https://mcp.example.org/call/notes/mcp": true,
		"http://127.0.0.1:8080/mcp":              true,
		"http://localhost/mcp":                   true,
		"http://mcp.example.org/call/notes/mcp":  false,
		"http://10.0.0.1/mcp":                    false,
	} {
		_, err := New(Config{URL: url, Auth: CallerToken()}, realClock{})
		if (err == nil) != ok {
			t.Errorf("%s: %v", url, err)
		}
	}
	if _, err := New(Config{URL: "https://mcp.example.org/mcp"}, realClock{}); err == nil {
		t.Error("an endpoint without authentication was accepted")
	}
}

// A gateway that refuses a request in the middle of a session must not leave the call without tools.
func TestCallerTokenRecoversFromARefusal(t *testing.T) {
	srv := newTokenServer(t)
	var refuse atomic.Bool
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse.Load() {
			http.Error(w, "authentication failure: token is expired", http.StatusUnauthorized)
			return
		}
		srv.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	b := newBackend(t, front.URL, func(c *Config) { c.Auth = CallerToken() })
	who, _ := liveCaller(t, realClock{}, "token-one", time.Now().Add(time.Hour))
	echo := func() (call.ToolResult, error) {
		return b.Call(context.Background(), who, name(t, "echo"), args(t, `{"text":"x"}`))
	}
	if _, err := echo(); err != nil {
		t.Fatal(err)
	}
	refuse.Store(true)
	res, err := echo()
	if err == nil && !res.Failed() {
		t.Fatalf("a refused call succeeded: %q", res.Text())
	}
	t.Logf("refused: err=%v text=%q", err, res.Text())
	refuse.Store(false)
	if res, err := echo(); err != nil || res.Failed() {
		t.Fatalf("after the refusal: %q %v", res.Text(), err)
	}
}
