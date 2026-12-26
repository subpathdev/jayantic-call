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
	Role    string `json:"role"`
	Content string `json:"content"`
}

type wireRequest struct {
	Model           string        `json:"model"`
	Messages        []wireMessage `json:"messages"`
	Stream          bool          `json:"stream"`
	ReasoningEffort string        `json:"reasoning_effort"`
}

type wireChunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *chat) Stream(ctx context.Context, history []call.Message) (call.TokenStream, error) {
	req := wireRequest{Model: c.model, Stream: true, ReasoningEffort: "none"}
	for _, m := range history {
		req.Messages = append(req.Messages, wireMessage{Role: m.Role.String(), Content: m.Text})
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
	return &stream{body: resp.Body, r: bufio.NewReaderSize(resp.Body, 64<<10)}, nil
}

type stream struct {
	body io.Closer
	r    *bufio.Reader
}

// Next returns the next non-empty piece of the answer, or io.EOF after [DONE].
func (s *stream) Next() (string, error) {
	for {
		line, err := s.r.ReadString('\n')
		if err != nil && line == "" {
			if err == io.EOF {
				return "", io.ErrUnexpectedEOF // the stream ended without [DONE]
			}
			return "", err
		}
		line = strings.TrimSpace(line)
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return "", io.EOF
		}
		var chunk wireChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return "", fmt.Errorf("chat: unreadable stream: %w", err)
		}
		if chunk.Error != nil {
			return "", fmt.Errorf("chat: %s", chunk.Error.Message)
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
			return chunk.Choices[0].Delta.Content, nil
		}
	}
}

// Close ends the HTTP request; the server sees the connection close and stops generating
// (to be verified with the probe-cancel command).
func (s *stream) Close() error { return s.body.Close() }
