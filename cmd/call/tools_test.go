package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
	"github.com/subpathdev/jayantic-call/internal/clock"
	"github.com/subpathdev/jayantic-call/internal/config"
	"github.com/subpathdev/jayantic-call/internal/upstream"
)

// seen records what reached one fake tool server.
type seen struct {
	mu   sync.Mutex
	auth []string
}

func (s *seen) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Compact(slices.Sorted(slices.Values(s.auth)))
}

func toolServer(t *testing.T, tool string, s *seen) string {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: tool}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		s.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(hs.Close)
	return hs.URL
}

func TestToolsOfTwoEndpointsKeepTheirCredentialsAndPeople(t *testing.T) {
	var shop, notes seen
	keyFile := func(name string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(name+"-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg, err := config.Load(env(map[string]string{
		"CALL_BACKEND_URL":             "http://127.0.0.1:1",
		"CALL_TOOLS_SHOPPING_URL":      toolServer(t, "list_items", &shop),
		"CALL_TOOLS_SHOPPING_KEY_FILE": keyFile("shop"),
		"CALL_TOOLS_NOTES_URL":         toolServer(t, "list_tasks", &notes),
		"CALL_TOOLS_ALLOW":             "jan=shopping,notes;anna=shopping",
	}))
	if err != nil {
		t.Fatal(err)
	}
	llm, err := upstream.New("http://127.0.0.1:1", upstream.Key{})
	if err != nil {
		t.Fatal(err)
	}
	tools, _, closers, err := newTools(cfg, clock.System(), llm, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, c := range closers {
			_ = c.Close()
		}
	})

	caller := func(who string) call.Caller {
		tok, err := call.ParseToken(who + "-token")
		if err != nil {
			t.Fatal(err)
		}
		id, err := call.NewIdentity(calltest.Caller(who).Subject(), time.Now().Add(time.Hour), call.ForwardToken(tok))
		if err != nil {
			t.Fatal(err)
		}
		c, err := call.NewCaller(id, clock.System())
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	names := func(who string) []string {
		specs, err := tools.Tools(context.Background(), caller(who))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range specs {
			out = append(out, s.Name.String())
		}
		return out
	}

	if got := names("anna"); !slices.Equal(got, []string{"list_items"}) {
		t.Errorf("anna is offered %v", got)
	}
	if got := notes.keys(); len(got) != 0 {
		t.Errorf("the notes server was asked for a person without the grant: %d requests' keys", len(got))
	}
	if got := names("jan"); !slices.Equal(got, []string{"list_items", "list_tasks"}) {
		t.Errorf("jan is offered %v", got)
	}
	if got := shop.keys(); !slices.Equal(got, []string{"Bearer shop-key"}) {
		t.Errorf("shopping got other keys: %d", len(got))
	}
	if got := notes.keys(); !slices.Equal(got, []string{"Bearer jan-token"}) {
		t.Errorf("notes got other credentials: %d", len(got))
	}
}

func TestShoppingGetsTheCallersTokenWithoutAKeyFile(t *testing.T) {
	var shop seen
	cfg, err := config.Load(env(map[string]string{
		"CALL_BACKEND_URL":        "http://127.0.0.1:1",
		"CALL_TOOLS_SHOPPING_URL": toolServer(t, "list_items", &shop),
		"CALL_TOOLS_ALLOW":        "jan=shopping",
	}))
	if err != nil {
		t.Fatal(err)
	}
	llm, err := upstream.New("http://127.0.0.1:1", upstream.Key{})
	if err != nil {
		t.Fatal(err)
	}
	tools, _, closers, err := newTools(cfg, clock.System(), llm, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, c := range closers {
			_ = c.Close()
		}
	})
	tok, err := call.ParseToken("jan-token")
	if err != nil {
		t.Fatal(err)
	}
	id, err := call.NewIdentity(calltest.Caller("jan").Subject(), time.Now().Add(time.Hour), call.ForwardToken(tok))
	if err != nil {
		t.Fatal(err)
	}
	c, err := call.NewCaller(id, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tools.Tools(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if got := shop.keys(); !slices.Equal(got, []string{"Bearer jan-token"}) {
		t.Errorf("shopping got other credentials: %d", len(got))
	}
}
