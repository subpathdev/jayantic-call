package mcpclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
	"github.com/subpathdev/jayantic-call/internal/upstream"
)

const testKey = "k3y-0123456789abcdef"

type echoIn struct {
	Text string `json:"text" jsonschema:"what to echo"`
}

// fakeServer is a real MCP server (the SDK's) behind an HTTP handler that checks the key and counts
// what it sees. Its tools answer with the subject header they received.
type fakeServer struct {
	*httptest.Server
	lists    atomic.Int32
	mu       sync.Mutex
	subjects []string
	sessions map[string]bool // Mcp-Session-Id values seen
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	f := &fakeServer{sessions: map[string]bool{}}
	newMCP := func() *mcp.Server {
		srv := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
		mcp.AddTool(srv, &mcp.Tool{Name: "echo", Description: "Echo the text with the caller"},
			func(_ context.Context, req *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, any, error) {
				who := req.GetExtra().Header.Get("X-Authenticated-Subject")
				f.mu.Lock()
				f.subjects = append(f.subjects, who)
				f.mu.Unlock()
				if in.Text == "boom" {
					return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "boom happened"}}}, nil, nil
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: who + ": " + in.Text}}}, nil, nil
			})
		return srv
	}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return newMCP() }, nil)
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			http.Error(w, "bad key "+r.Header.Get("Authorization"), http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Authenticated-Subject") == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		if id := r.Header.Get("Mcp-Session-Id"); id != "" {
			f.mu.Lock()
			f.sessions[id] = true
			f.mu.Unlock()
		}
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), `"tools/list"`) {
				f.lists.Add(1)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeServer) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.subjects...)
}

func newBackend(t *testing.T, url string, mod func(*Config)) Backend {
	t.Helper()
	key, err := upstream.ParseKey(testKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{URL: url, Auth: ServiceKey(key)}
	if mod != nil {
		mod(&cfg)
	}
	b, err := New(cfg, realClock{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

func sub(t *testing.T, s string) call.Caller {
	t.Helper()
	return calltest.Caller(s)
}

func args(t *testing.T, s string) call.ToolArgs {
	t.Helper()
	a, err := call.ParseToolArgs([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func name(t *testing.T, s string) call.ToolName {
	t.Helper()
	n, err := call.ParseToolName(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestListAndCache(t *testing.T) {
	f := newFakeServer(t)
	b := newBackend(t, f.URL, nil)
	specs, err := b.List(context.Background(), sub(t, "jan"))
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 1 || specs[0].Name.String() != "echo" || specs[0].Description == "" || !strings.Contains(string(specs[0].Schema), `"text"`) {
		t.Fatalf("specs = %+v", specs)
	}
	// A second person gets the cached list without another request.
	if _, err := b.List(context.Background(), sub(t, "partner")); err != nil {
		t.Fatal(err)
	}
	if n := f.lists.Load(); n != 1 {
		t.Errorf("tools/list requests = %d, want 1", n)
	}
}

func TestCallSendsTheKeyAndEachPersonsSubject(t *testing.T) {
	f := newFakeServer(t)
	b := newBackend(t, f.URL, nil)
	var wg sync.WaitGroup
	for _, who := range []string{"jan", "partner", "jan", "partner", "jan"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := b.Call(context.Background(), sub(t, who), name(t, "echo"), args(t, `{"text":"hallo"}`))
			if err != nil {
				t.Error(err)
				return
			}
			if res.Failed() || res.Text() != who+": hallo" {
				t.Errorf("%s got %q (failed %v)", who, res.Text(), res.Failed())
			}
		}()
	}
	wg.Wait()
	f.mu.Lock()
	n := len(f.sessions)
	f.mu.Unlock()
	if n != 2 {
		t.Errorf("MCP sessions = %d, want one per person", n)
	}
	for _, s := range f.seen() {
		if s != "jan" && s != "partner" {
			t.Errorf("unexpected subject %q", s)
		}
	}
}

func TestToolErrorIsAFailedResult(t *testing.T) {
	f := newFakeServer(t)
	b := newBackend(t, f.URL, nil)
	res, err := b.Call(context.Background(), sub(t, "jan"), name(t, "echo"), args(t, `{"text":"boom"}`))
	if err != nil || !res.Failed() || res.Text() != "boom happened" {
		t.Errorf("res %q failed %v err %v", res.Text(), res.Failed(), err)
	}
}

func TestArgumentsThatDoNotFitAreAFailedResult(t *testing.T) {
	f := newFakeServer(t)
	b := newBackend(t, f.URL, nil)
	res, err := b.Call(context.Background(), sub(t, "jan"), name(t, "echo"), args(t, `{"text":42}`))
	if err != nil || !res.Failed() {
		t.Errorf("res %q failed %v err %v", res.Text(), res.Failed(), err)
	}
}

func TestWrongKeyIsUnavailableAndNeverEchoesTheKey(t *testing.T) {
	f := newFakeServer(t)
	wrong, _ := upstream.ParseKey("another-key-value")
	b, err := New(Config{URL: f.URL, Auth: ServiceKey(wrong)}, realClock{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	_, err = b.Call(context.Background(), sub(t, "jan"), name(t, "echo"), args(t, `{"text":"x"}`))
	if !errors.Is(err, call.ErrToolUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "another-key-value") || strings.Contains(err.Error(), testKey) {
		t.Errorf("the error shows a key: %v", err)
	}
}

func TestServerDownIsUnavailable(t *testing.T) {
	f := newFakeServer(t)
	f.Close()
	b := newBackend(t, f.URL, func(c *Config) { c.ConnectTimeout = time.Second })
	_, err := b.Call(context.Background(), sub(t, "jan"), name(t, "echo"), args(t, `{"text":"x"}`))
	if !errors.Is(err, call.ErrToolUnavailable) {
		t.Errorf("err = %v", err)
	}
}

func TestSessionLostOnTheServerIsRecovered(t *testing.T) {
	var mu sync.Mutex
	var current *fakeServer
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		c := current
		mu.Unlock()
		c.Config.Handler.ServeHTTP(w, r)
	}))
	defer front.Close()
	current = newFakeServer(t)
	b := newBackend(t, front.URL, nil)
	if _, err := b.Call(context.Background(), sub(t, "jan"), name(t, "echo"), args(t, `{"text":"1"}`)); err != nil {
		t.Fatal(err)
	}
	// The server restarts and knows no session any more.
	mu.Lock()
	current = newFakeServer(t)
	mu.Unlock()
	res, err := b.Call(context.Background(), sub(t, "jan"), name(t, "echo"), args(t, `{"text":"2"}`))
	if err != nil || res.Text() != "jan: 2" {
		t.Errorf("res %q err %v", res.Text(), err)
	}
}

func TestContextTimeoutIsNotMistakenForAnOutage(t *testing.T) {
	f := newFakeServer(t)
	b := newBackend(t, f.URL, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := b.Call(ctx, sub(t, "jan"), name(t, "echo"), args(t, `{"text":"x"}`))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestNewRejectsBadURLs(t *testing.T) {
	for _, u := range []string{"", "ftp://x", "mcp.example", "http://"} {
		if _, err := New(Config{URL: u, Auth: ServiceKey(upstream.Key{})}, calltest.NewClock()); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}
