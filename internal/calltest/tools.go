package calltest

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// Round is one model answer of a scripted ToolLLM: some text, then some tool calls.
type Round struct {
	Text  string
	Calls []call.ToolCall
	Err   error
}

// ToolLLM is a call.ToolChat that plays Rounds in order, one per request; after the last round it
// repeats the last one. It records what it was asked.
type ToolLLM struct {
	Rounds []Round

	mu       sync.Mutex
	asked    [][]call.Message
	offered  [][]call.ToolSpec
	requests int
}

// StreamTools implements call.ToolChat.
func (l *ToolLLM) StreamTools(_ context.Context, msgs []call.Message, tools []call.ToolSpec) (call.ReplyStream, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, append([]call.Message(nil), msgs...))
	l.offered = append(l.offered, append([]call.ToolSpec(nil), tools...))
	i := l.requests
	l.requests++
	if i >= len(l.Rounds) {
		i = len(l.Rounds) - 1
	}
	r := l.Rounds[i]
	if r.Err != nil {
		return nil, r.Err
	}
	var replies []call.Reply
	if r.Text != "" {
		replies = append(replies, call.Reply{Text: r.Text})
	}
	for _, c := range r.Calls {
		c := c
		replies = append(replies, call.Reply{Call: &c})
	}
	return &replyStream{replies: replies}, nil
}

// Asked returns the messages of every request.
func (l *ToolLLM) Asked() [][]call.Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]call.Message(nil), l.asked...)
}

// Offered returns the tools of every request.
func (l *ToolLLM) Offered() [][]call.ToolSpec {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]call.ToolSpec(nil), l.offered...)
}

type replyStream struct {
	replies []call.Reply
	i       int
}

func (s *replyStream) Next() (call.Reply, error) {
	if s.i >= len(s.replies) {
		return call.Reply{}, io.EOF
	}
	s.i++
	return s.replies[s.i-1], nil
}

func (s *replyStream) Close() error { return nil }

// Call makes a tool call for a test.
func Call(id, name, args string) call.ToolCall {
	n, err := call.ParseToolName(name)
	if err != nil {
		panic(err)
	}
	a, err := call.ParseToolArgs([]byte(args))
	if err != nil {
		panic(err)
	}
	return call.ToolCall{ID: id, Name: n, Args: a}
}

// Def is a call.ToolDef for tests.
type Def struct {
	Tool, Group  string
	IsWrite      bool
	Desc         string
	ReadbackText string
	ReadbackErr  error
}

// Name implements call.ToolDef.
func (d Def) Name() call.ToolName {
	n, err := call.ParseToolName(d.Tool)
	if err != nil {
		panic(err)
	}
	return n
}

// Endpoint implements call.ToolDef.
func (d Def) Endpoint() call.Endpoint {
	e, err := call.ParseEndpoint(d.Group)
	if err != nil {
		panic(err)
	}
	return e
}

// Write implements call.ToolDef.
func (d Def) Write() bool { return d.IsWrite }

// Description implements call.ToolDef.
func (d Def) Description() string { return d.Desc }

// Readback implements call.ToolDef.
func (d Def) Readback(call.Language, call.ToolArgs) (string, error) {
	return d.ReadbackText, d.ReadbackErr
}

// Backend is a call.ToolBackend that answers from a table and records the calls.
type Backend struct {
	Specs   []call.ToolSpec
	ListErr error
	// Results maps a tool name to its result; Err fails every call.
	Results map[string]call.ToolResult
	Err     error
	Delay   time.Duration

	mu    sync.Mutex
	calls []BackendCall
}

// BackendCall is one call a Backend received.
type BackendCall struct {
	Subject string
	Tool    string
	Args    string
}

// List implements call.ToolBackend.
func (b *Backend) List(context.Context, call.Caller) ([]call.ToolSpec, error) {
	return b.Specs, b.ListErr
}

// Call implements call.ToolBackend.
func (b *Backend) Call(ctx context.Context, who call.Caller, name call.ToolName, args call.ToolArgs) (call.ToolResult, error) {
	sub := who.Subject()
	b.mu.Lock()
	b.calls = append(b.calls, BackendCall{Subject: sub.String(), Tool: name.String(), Args: string(args.JSON())})
	b.mu.Unlock()
	if err := sleep(ctx, b.Delay); err != nil {
		return call.ToolResult{}, err
	}
	if b.Err != nil {
		return call.ToolResult{}, b.Err
	}
	r, ok := b.Results[name.String()]
	if !ok {
		return call.ToolResult{}, errors.New("calltest: no result for " + name.String())
	}
	return r, nil
}

// Calls returns what the backend was asked to run.
func (b *Backend) Calls() []BackendCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]BackendCall(nil), b.calls...)
}

// Spec makes a ToolSpec for a test.
func Spec(name, desc string) call.ToolSpec {
	n, err := call.ParseToolName(name)
	if err != nil {
		panic(err)
	}
	return call.ToolSpec{Name: n, Description: desc, Schema: []byte(`{"type":"object"}`)}
}

// Caller is a call.Caller of a person without a token. It panics on an invalid subject.
func Caller(subject string) call.Caller {
	s, err := call.ParseSubject(subject)
	if err != nil {
		panic(err)
	}
	return person{s}
}

type person struct{ s call.Subject }

func (p person) Subject() call.Subject     { return p.s }
func (p person) Token() (call.Token, bool) { return call.Token{}, false }
