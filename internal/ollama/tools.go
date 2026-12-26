package ollama

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"sort"

	"context"
	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/upstream"
)

// NewToolChat returns the model with tools: the same endpoint as NewChat, plus the "tools"
// parameter. Ollama sends a tool call whole in one delta; the adapter still joins the pieces of a
// call by index, as the OpenAI format allows, and hands each call out after the text.
func NewToolChat(up upstream.Upstream, model string) call.ToolChat {
	return &chat{gw: up, model: model}
}

func (c *chat) StreamTools(ctx context.Context, msgs []call.Message, tools []call.ToolSpec) (call.ReplyStream, error) {
	body, err := c.open(ctx, msgs, tools)
	if err != nil {
		return nil, err
	}
	return &replyStream{stream: stream{body: body, r: bufio.NewReaderSize(body, 64<<10)}, parts: map[int]*wireToolCall{}}, nil
}

type replyStream struct {
	stream
	parts map[int]*wireToolCall
	calls []call.ToolCall
	done  bool
}

func (s *replyStream) Next() (call.Reply, error) {
	for {
		if s.done {
			if len(s.calls) == 0 {
				return call.Reply{}, io.EOF
			}
			c := s.calls[0]
			s.calls = s.calls[1:]
			return call.Reply{Call: &c}, nil
		}
		chunk, err := s.chunk()
		if errors.Is(err, io.EOF) {
			s.finish()
			continue
		}
		if err != nil {
			return call.Reply{}, err
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		d := chunk.Choices[0].Delta
		for _, tc := range d.ToolCalls {
			p := s.parts[tc.Index]
			if p == nil {
				p = &wireToolCall{Index: tc.Index}
				s.parts[tc.Index] = p
			}
			if tc.ID != "" {
				p.ID = tc.ID
			}
			if tc.Function.Name != "" {
				p.Function.Name = tc.Function.Name
			}
			p.Function.Arguments += tc.Function.Arguments
		}
		if d.Content != "" {
			return call.Reply{Text: d.Content}, nil
		}
	}
}

// finish turns the collected pieces into calls, in the order of their index. A call whose name or
// arguments the domain's values refuse keeps the zero value of that field, which the tool runner
// answers with "not allowed" or "invalid arguments" so the model can try again.
func (s *replyStream) finish() {
	s.done = true
	idx := make([]int, 0, len(s.parts))
	for i := range s.parts {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		p := s.parts[i]
		var c call.ToolCall
		c.ID = p.ID
		if c.ID == "" {
			c.ID = fmt.Sprintf("call_%d", i)
		}
		c.Name, _ = call.ParseToolName(p.Function.Name)
		c.Args, _ = call.ParseToolArgs([]byte(p.Function.Arguments))
		s.calls = append(s.calls, c)
	}
}
