package wsapi_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
	"github.com/subpathdev/jayantic-call/internal/clock"
	"github.com/subpathdev/jayantic-call/internal/mcpclient"
	"github.com/subpathdev/jayantic-call/internal/prommetrics"
	"github.com/subpathdev/jayantic-call/internal/shoptools"
	"github.com/subpathdev/jayantic-call/internal/upstream"
	"github.com/subpathdev/jayantic-call/internal/wsapi"
)

// shopServer is a fake of the shopping MCP server: the same tool names, answers from a table, and a
// record of who asked for what. It requires the key and the subject header like the real route does.
type shopServer struct {
	*httptest.Server
	mu    sync.Mutex
	calls []string // "<subject> <tool>"
}

func newShopServer(t *testing.T) *shopServer {
	t.Helper()
	s := &shopServer{}
	mk := func() *mcp.Server {
		srv := mcp.NewServer(&mcp.Implementation{Name: "shopping", Version: "1"}, nil)
		for _, name := range []string{"list_items", "list_categories", "add_items", "check_items", "update_items", "remove_items", "clear_bought"} {
			mcp.AddTool(srv, &mcp.Tool{Name: name, Description: "server text for " + name},
				func(_ context.Context, req *mcp.CallToolRequest, in map[string]any) (*mcp.CallToolResult, any, error) {
					s.mu.Lock()
					s.calls = append(s.calls, req.GetExtra().Header.Get("X-Authenticated-Subject")+" "+req.Params.Name)
					s.mu.Unlock()
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"changed":true,"open":[{"category":"Obst","items":[{"name":"Äpfel"}]}]}`}}}, nil, nil
				})
		}
		return srv
	}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mk() }, nil)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer shop-key" || r.Header.Get("X-Authenticated-Subject") == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *shopServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

type toolEnv struct {
	*env
	model *calltest.ToolLLM
	shop  *shopServer
}

// newToolEnv wires the real Service, the real catalogue, the real MCP client and the real
// WebSocket handler; only the speech and model backends and the tool server are fakes. "jan" may use
// the shopping tools, "anna" has no rule.
func newToolEnv(t *testing.T, rounds []calltest.Round) *toolEnv {
	t.Helper()
	te := &toolEnv{model: &calltest.ToolLLM{Rounds: rounds}, shop: newShopServer(t)}
	e := &env{val: calltest.NewValidator(), stt: &calltest.STT{Text: "Setz Milch auf die Liste"}, llm: &calltest.LLM{Answer: "Ich habe keine Werkzeuge."}}
	e.val.Add("jan-token", "jan", time.Now().Add(time.Hour))
	e.val.Add("anna-token", "anna", time.Now().Add(time.Hour))
	e.prom = prommetrics.New(prommetrics.WithTools(shoptools.Names()...))
	key, _ := upstream.ParseKey("shop-key")
	b, err := mcpclient.New(mcpclient.Config{URL: te.shop.URL, Auth: mcpclient.ServiceKey(key)}, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	ep, _ := call.ParseEndpoint(shoptools.EndpointName)
	jan, _ := call.ParseSubject("jan")
	tb, err := call.NewToolbox(call.ToolboxConfig{
		Catalogue: shoptools.Catalogue(), Backends: map[call.Endpoint]call.ToolBackend{ep: b},
		Rules: []call.ToolRule{{Subject: jan, Grants: []string{"shopping"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := call.NewService(call.Settings{Chunker: call.ChunkerOptions{MinWords: 3}, IdleCheck: -1, ConfirmTimeout: 5 * time.Second}, call.Deps{
		Transcriber: e.stt, Chat: e.llm, Synthesizer: &calltest.TTS{}, Validator: e.val, Access: calltest.Deny{},
		Clock: clock.System(), Observer: &calltest.Marks{}, Metrics: e.prom, Tools: tb, ToolChat: te.model,
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := wsapi.NewHandler(svc, wsapi.Options{Lead: 50 * time.Millisecond, OutRate: 22050})
	if err != nil {
		t.Fatal(err)
	}
	e.srv = httptest.NewServer(h)
	e.svc = svc
	t.Cleanup(func() { svc.Shutdown(); e.srv.Close() })
	te.env = e
	return te
}

// collect reads until the type arrives and returns the compact "type[:detail]" list of what came.
func collect(c *client, until string) (last msg, seen []string) {
	c.t.Helper()
	m, before := c.until(until, 5*time.Second)
	for _, x := range append(before, m) {
		d := x.typ()
		switch x.typ() {
		case "state":
			d += ":" + x["state"].(string)
		case "tool":
			d += ":" + x["name"].(string) + ":" + x["phase"].(string)
		}
		seen = append(seen, d)
	}
	return m, seen
}

func has(seen []string, want string) bool {
	for _, s := range seen {
		if s == want {
			return true
		}
	}
	return false
}

func TestToolReadOverTheWire(t *testing.T) {
	te := newToolEnv(t, []calltest.Round{
		{Calls: []call.ToolCall{calltest.Call("c1", "list_items", `{"language":"de"}`)}},
		{Text: "Auf der Liste stehen Äpfel und sonst nichts."},
	})
	te.stt.Text = "Was steht auf der Einkaufsliste"
	c, _ := te.start(t, "jan-token", "")
	c.speak()
	_, seen := collect(c, "turn.done")
	for _, want := range []string{"tool:list_items:started", "tool:list_items:done", "reply.text"} {
		if !has(seen, want) {
			t.Errorf("missing %s in %v", want, seen)
		}
	}
	if has(seen, "state:confirming") {
		t.Errorf("a read tool asked: %v", seen)
	}
	if got := te.shop.seen(); len(got) != 1 || got[0] != "jan list_items" {
		t.Errorf("tool server saw %v", got)
	}
	offered := te.model.Offered()[0]
	if len(offered) != 6 {
		t.Errorf("model was offered %d tools, want the 6 of the catalogue (not clear_bought)", len(offered))
	}
	for _, o := range offered {
		if o.Name.String() == "clear_bought" {
			t.Error("clear_bought is offered")
		}
	}
}

func TestToolWriteConfirmedOverTheWire(t *testing.T) {
	te := newToolEnv(t, []calltest.Round{
		{Calls: []call.ToolCall{calltest.Call("c1", "add_items", `{"items":[{"name":"Milch","quantity":"2"}]}`)}},
		{Text: "Erledigt, zwei Milch stehen auf der Liste."},
	})
	c, _ := te.start(t, "jan-token", "")
	c.speak()
	_, seen := collect(c, "turn.done")
	if !has(seen, "reply.text") || has(seen, "tool:add_items:started") {
		t.Fatalf("the question: %v", seen)
	}
	// The question was sent, then the call waits: turn.done, state confirming, tool confirm.
	st, _ := c.until("state", 2*time.Second)
	if st["state"] != "confirming" {
		t.Fatalf("state after the question: %v", st)
	}
	ev, _ := c.until("tool", 2*time.Second)
	if ev["name"] != "add_items" || ev["phase"] != "confirm" || ev.num("expires_s") != 5 || ev["args"] != nil || ev["arguments"] != nil {
		t.Fatalf("tool event: %v", ev)
	}
	if got := te.shop.seen(); len(got) != 0 {
		t.Fatalf("the tool server was called before the yes: %v", got)
	}

	te.stt.Text = "Ja, bitte"
	c.speak()
	_, seen = collect(c, "turn.done")
	for _, want := range []string{"tool:add_items:started", "tool:add_items:done"} {
		if !has(seen, want) {
			t.Errorf("missing %s in %v", want, seen)
		}
	}
	if got := te.shop.seen(); len(got) != 1 || got[0] != "jan add_items" {
		t.Errorf("tool server saw %v", got)
	}

	var sb strings.Builder
	rec := httptest.NewRecorder()
	te.prom.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	b, _ := io.ReadAll(rec.Body)
	sb.Write(b)
	for _, want := range []string{
		`jayantic_call_tool_calls_total{outcome="ok",tool="add_items"} 1`,
		`jayantic_call_confirmations_total{result="yes"} 1`,
		`jayantic_call_tool_seconds_count{tool="add_items"} 1`,
	} {
		if !strings.Contains(sb.String(), want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	if strings.Contains(sb.String(), "jan") {
		t.Error("a metric carries the subject")
	}
}

func TestToolWriteDeclinedOverTheWire(t *testing.T) {
	te := newToolEnv(t, []calltest.Round{{Calls: []call.ToolCall{calltest.Call("c1", "add_items", `{"items":[{"name":"Milch"}]}`)}}})
	c, _ := te.start(t, "jan-token", "")
	c.speak()
	collect(c, "turn.done")
	te.stt.Text = "Nein"
	c.speak()
	_, seen := collect(c, "turn.done")
	if !has(seen, "tool:add_items:declined") {
		t.Errorf("seen %v", seen)
	}
	if got := te.shop.seen(); len(got) != 0 {
		t.Errorf("a no ran the tool: %v", got)
	}
}

func TestPersonWithoutRightsHasNoToolsOverTheWire(t *testing.T) {
	te := newToolEnv(t, []calltest.Round{{Calls: []call.ToolCall{calltest.Call("c1", "add_items", `{"items":[{"name":"Milch"}]}`)}}})
	c, _ := te.start(t, "anna-token", "")
	c.speak()
	_, seen := collect(c, "turn.done")
	for _, s := range seen {
		if strings.HasPrefix(s, "tool") || s == "state:confirming" {
			t.Errorf("anna saw %v", seen)
		}
	}
	if len(te.model.Asked()) != 0 || len(te.shop.seen()) != 0 {
		t.Error("the tool model or the tool server was used for a person without rights")
	}
}
