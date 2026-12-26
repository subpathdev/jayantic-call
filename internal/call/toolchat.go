package call

import "context"

// ToolChat is Chat with tools: the model may answer with text, with tool calls, or with text first
// and calls after it. It is a separate port so that the plain Chat stays small.
type ToolChat interface {
	// StreamTools starts a streamed answer to the messages (system prompt included) with the tools
	// the model may call.
	StreamTools(ctx context.Context, msgs []Message, tools []ToolSpec) (ReplyStream, error)
}

// ReplyStream yields the answer piece by piece. Next returns io.EOF after the last piece. Close ends
// the request, which must stop generation on the server.
type ReplyStream interface {
	Next() (Reply, error)
	Close() error
}

// Reply is one piece of a model answer: a piece of text, or a complete tool call (plain data, kept:
// exactly one field is set).
type Reply struct {
	Text string
	Call *ToolCall
}
