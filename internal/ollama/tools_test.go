package ollama

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/subpathdev/jayantic-call/internal/call"
)

func toolSpec(t *testing.T) call.ToolSpec {
	t.Helper()
	n, _ := call.ParseToolName("add_items")
	return call.ToolSpec{Name: n, Description: "Add", Schema: []byte(`{"type":"object","properties":{"items":{"type":"array"}}}`)}
}

func readAll(t *testing.T, s call.ReplyStream) (text string, calls []call.ToolCall) {
	t.Helper()
	for {
		r, err := s.Next()
		if r.Text != "" {
			text += r.Text
		}
		if r.Call != nil {
			calls = append(calls, *r.Call)
		}
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestStreamToolsParsesACompleteCall(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		io.WriteString(w, `data: {"choices":[{"delta":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","index":0,"type":"function","function":{"name":"add_items","arguments":"{\"items\":[{\"name\":\"Milch\"}]}"}}]}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[],"usage":{"prompt_tokens":3}}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	hist := []call.Message{
		{Role: call.RoleSystem, Text: "sys"},
		{Role: call.RoleUser, Text: "Setz Milch auf die Liste"},
	}
	s, err := NewToolChat(fakeGW{srv.URL}, "m").StreamTools(context.Background(), hist, []call.ToolSpec{toolSpec(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	text, calls := readAll(t, s)
	if text != "" || len(calls) != 1 || calls[0].ID != "call_1" || calls[0].Name.String() != "add_items" || string(calls[0].Args.JSON()) != `{"items":[{"name":"Milch"}]}` {
		t.Fatalf("text %q calls %+v", text, calls)
	}
	for _, want := range []string{`"tools":[{"type":"function","function":{"name":"add_items","description":"Add","parameters":{"type":"object"`, `"reasoning_effort":"none"`, `"stream":true`} {
		if !strings.Contains(body, want) {
			t.Errorf("request %s lacks %s", body, want)
		}
	}
}

func TestStreamToolsJoinsFragmentsAndKeepsTextFirst(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"Moment. "}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"check_items","arguments":"{\"names\":"}}]}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"b","function":{"name":"remove_items","arguments":"{\"names\":[\"x\"]}"}}]}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"[\"Milch\"]}"}}]}}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	s, err := NewToolChat(fakeGW{srv.URL}, "m").StreamTools(context.Background(), []call.Message{{Role: call.RoleUser, Text: "x"}}, []call.ToolSpec{toolSpec(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	text, calls := readAll(t, s)
	if text != "Moment. " || len(calls) != 2 {
		t.Fatalf("text %q calls %+v", text, calls)
	}
	if calls[0].Name.String() != "check_items" || string(calls[0].Args.JSON()) != `{"names":["Milch"]}` || calls[1].Name.String() != "remove_items" {
		t.Errorf("calls = %+v", calls)
	}
}

func TestStreamToolsKeepsABadCallForTheToolRunnerToRefuse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"Rm -rf","arguments":"not json"}}]}}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	s, _ := NewToolChat(fakeGW{srv.URL}, "m").StreamTools(context.Background(), []call.Message{{Role: call.RoleUser, Text: "x"}}, nil)
	defer s.Close()
	_, calls := readAll(t, s)
	if len(calls) != 1 || !calls[0].Name.IsZero() || !calls[0].Args.IsZero() {
		t.Errorf("calls = %+v", calls)
	}
}

func TestToolMessagesGoOutInTheOpenAIShape(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	n, _ := call.ParseToolName("add_items")
	a, _ := call.ParseToolArgs([]byte(`{"items":[{"name":"Milch"}]}`))
	hist := []call.Message{
		{Role: call.RoleUser, Text: "Setz Milch auf die Liste"},
		{Role: call.RoleAssistant, Calls: []call.ToolCall{{ID: "c1", Name: n, Args: a}}},
		{Role: call.RoleTool, CallID: "c1", Text: `{"changed":true}`},
	}
	s, err := NewToolChat(fakeGW{srv.URL}, "m").StreamTools(context.Background(), hist, []call.ToolSpec{toolSpec(t)})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	for _, want := range []string{
		`"role":"assistant","content":"","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"add_items","arguments":"{\"items\":[{\"name\":\"Milch\"}]}"}}]`,
		`"role":"tool","content":"{\"changed\":true}","tool_call_id":"c1"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("request %s\nlacks %s", body, want)
		}
	}
}

func TestPlainStreamSendsNoTools(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	s, _ := NewChat(fakeGW{srv.URL}, "m").Stream(context.Background(), []call.Message{{Role: call.RoleUser, Text: "Hi"}})
	s.Close()
	if strings.Contains(body, "tools") || strings.Contains(body, "tool_call") {
		t.Errorf("plain request: %s", body)
	}
}
