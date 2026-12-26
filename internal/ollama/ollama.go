// Package ollama implements the call domain's Chat port with Ollama's OpenAI-compatible
// streaming endpoint (/v1/chat/completions, server-sent events) behind the gateway or directly.
package ollama

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/upstream"
)

// NewChat returns a Chat for one model. Thinking is switched off with reasoning_effort "none":
// gemma4 and qwen3 otherwise stream a long "reasoning" before the first word of the answer.
func NewChat(up upstream.Upstream, model string) call.Chat {
	return &chat{gw: up, model: model}
}

type chat struct {
	gw    upstream.Upstream
	model string
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

// wireToolCall is a tool call of the model, in a request (complete) or in a stream delta (in pieces,
// told apart by Index).
type wireToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type wireRequest struct {
	Model           string        `json:"model"`
	Messages        []wireMessage `json:"messages"`
	Tools           []wireTool    `json:"tools,omitempty"`
	Stream          bool          `json:"stream"`
	ReasoningEffort string        `json:"reasoning_effort"`
}

type wireChunk struct {
	Choices []struct {
		Delta struct {
			Content   string         `json:"content"`
			ToolCalls []wireToolCall `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *chat) Stream(ctx context.Context, history []call.Message) (call.TokenStream, error) {
	body, err := c.open(ctx, history, nil)
	if err != nil {
		return nil, err
	}
	return &stream{body: body, r: bufio.NewReaderSize(body, 64<<10)}, nil
}

// open sends the streaming request and returns the response body.
func (c *chat) open(ctx context.Context, history []call.Message, tools []call.ToolSpec) (io.ReadCloser, error) {
	req := wireRequest{Model: c.model, Stream: true, ReasoningEffort: "none"}
	for _, m := range history {
		wm := wireMessage{Role: m.Role.String(), Content: m.Text, ToolCallID: m.CallID}
		for i, tc := range m.Calls {
			w := wireToolCall{Index: i, ID: tc.ID, Type: "function"}
			w.Function.Name = tc.Name.String()
			w.Function.Arguments = string(tc.Args.JSON())
			wm.ToolCalls = append(wm.ToolCalls, w)
		}
		req.Messages = append(req.Messages, wm)
	}
	for _, t := range tools {
		w := wireTool{Type: "function"}
		w.Function.Name, w.Function.Description, w.Function.Parameters = t.Name.String(), t.Description, json.RawMessage(t.Schema)
		req.Tools = append(req.Tools, w)
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := c.gw.NewRequest(ctx, "POST", "/v1/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	resp, err := c.gw.Do(httpReq) //nolint:bodyclose // the body is closed by the stream returned below
	if err != nil {
		return nil, fmt.Errorf("chat: %w", err)
	}
	return resp.Body, nil
}

type stream struct {
	body io.Closer
	r    *bufio.Reader
}

// Next returns the next non-empty piece of the answer, or io.EOF after [DONE].
func (s *stream) Next() (string, error) {
	for {
		chunk, err := s.chunk()
		if err != nil {
			return "", err
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
			return chunk.Choices[0].Delta.Content, nil
		}
	}
}

// chunk returns the next decoded event, or io.EOF after [DONE].
func (s *stream) chunk() (wireChunk, error) {
	for {
		line, err := s.r.ReadString('\n')
		if err != nil && line == "" {
			if err == io.EOF {
				return wireChunk{}, io.ErrUnexpectedEOF // the stream ended without [DONE]
			}
			return wireChunk{}, err
		}
		line = strings.TrimSpace(line)
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return wireChunk{}, io.EOF
		}
		var chunk wireChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return wireChunk{}, fmt.Errorf("chat: unreadable stream: %w", err)
		}
		if chunk.Error != nil {
			return wireChunk{}, fmt.Errorf("chat: %s", chunk.Error.Message)
		}
		return chunk, nil
	}
}

// Close ends the HTTP request; the server sees the connection close and stops generating
// (to be verified with the probe-cancel command).
func (s *stream) Close() error { return s.body.Close() }
