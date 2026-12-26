package call

import (
	"context"
	"errors"
	"time"
)

// Transcriber turns one finished utterance into text. It returns "" for no speech.
type Transcriber interface {
	Transcribe(ctx context.Context, utterance PCM, lang Language) (string, error)
}

// Chat starts a streamed model answer for a history.
type Chat interface {
	Stream(ctx context.Context, history []Message) (TokenStream, error)
}

// TokenStream yields the answer piece by piece. Next returns io.EOF after the last piece.
// Close ends the request, which must stop generation on the server.
type TokenStream interface {
	Next() (string, error)
	Close() error
}

// Synthesizer speaks one sentence. voice is the zero value when the client chose none.
type Synthesizer interface {
	Synthesize(ctx context.Context, text string, lang Language, voice Voice) (PCM, error)
}

// Warmer prepares the backends for a call that just started (loads models, opens connections), so
// that the first question does not pay for it. It is best effort: an error only shows in the logs.
type Warmer interface {
	Warm(ctx context.Context, lang Language) error
}

// Clock tells the time and waits; the domain never calls time.Now or time.After itself.
type Clock interface {
	Now() time.Time
	// After returns a channel that receives the time once d has passed.
	After(d time.Duration) <-chan time.Time
}

// Clip is one synthesised sentence on its way to the client (plain data, kept: no rule of its own).
type Clip struct {
	Turn     TurnID
	Sentence int
	Audio    PCM
}

// Output is everything a call says to its client, implemented by the transport. Except for Clip,
// the methods must not block: the session calls them while it holds its lock.
type Output interface {
	State(State)
	Transcript(TurnID, string)
	ReplyText(turn TurnID, sentence int, text string)
	// Clip sends one sentence of audio paced so that the client never holds much more than a short
	// lead of unplayed audio, and returns when the whole clip is sent or ctx ended. It is the only
	// method that may block.
	Clip(ctx context.Context, c Clip) error
	// Played estimates how much of the turn's audio the client has played, from what was sent and
	// the time since. Used when the client could not say (see Session.Interrupt).
	Played(TurnID) time.Duration
	// TurnDone says the whole answer was sent.
	TurnDone(TurnID)
	// TurnCancelled says an unfinished answer was stopped.
	TurnCancelled(TurnID)
	TokenExpiring(in time.Duration)
	Failure(Failure)
	// Bye says the service ends the call.
	Bye(EndReason)
}

// Failure is a problem the client is told about.
type Failure struct {
	Kind    FailureKind
	Message string
	Fatal   bool
}

// FailureKind is a closed set of problems that have a name on the wire (kept as an enum).
type FailureKind uint8

// The failures a call reports to its client.
const (
	FailInternal FailureKind = iota + 1
	FailSpeechToText
	FailModel
	FailSpeechSynthesis
	FailUnsupported
	FailTokenInvalid
)

func (k FailureKind) String() string {
	switch k {
	case FailSpeechToText:
		return "stt_failed"
	case FailModel:
		return "model_failed"
	case FailSpeechSynthesis:
		return "tts_failed"
	case FailUnsupported:
		return "unsupported"
	case FailTokenInvalid:
		return "token_invalid"
	}
	return "internal"
}

// EndReason says why a call ended.
type EndReason uint8

// The reasons a call ends.
const (
	EndBye EndReason = iota + 1 // the client said bye
	EndMaxDuration
	EndIdle
	EndTokenExpired
	EndReplaced // the same person started another call
	EndResumeExpired
	EndShutdown
	EndDropped
)

func (r EndReason) String() string {
	switch r {
	case EndBye:
		return "bye"
	case EndMaxDuration:
		return "max_duration"
	case EndIdle:
		return "idle"
	case EndTokenExpired:
		return "token_expired"
	case EndReplaced:
		return "replaced"
	case EndResumeExpired:
		return "resume_expired"
	case EndShutdown:
		return "shutdown"
	case EndDropped:
		return "dropped"
	}
	return "unknown"
}

// MarkKind names a point on a turn's timeline.
type MarkKind uint8

// The points a turn reports. None of them carries text.
const (
	MarkSpeechEnd     MarkKind = iota + 1 // last voiced frame (At is that time)
	MarkEndpoint                          // the session got speech.end
	MarkTranscript                        // STT returned
	MarkFirstToken                        // first model token
	MarkSentence                          // a sentence left the chunker
	MarkFirstSynth                        // first sentence synthesised
	MarkFirstAudio                        // first clip handed to the output
	MarkTurnDone                          // answer fully sent
	MarkBargeDetected                     // the interrupt reached the session
	MarkCancelDone                        // STT/model/TTS/output all finished after cancel
	MarkState                             // state change (Detail: "from>to")
	MarkError                             // a stage failed (Detail: stage and error text)
	MarkHeard                             // history after the turn (Detail: number of sentences kept)
	MarkAnnounced                         // the service's own question was spoken
	MarkCallStart                         // call opened (Detail: "new" or "resumed")
	MarkCallEnd                           // call ended (Detail: reason)
	MarkDetached                          // connection lost, call kept for resume
	MarkWarmed                            // backends warmed up (Detail: how long it took)
)

// Mark is one timeline entry. Detail never holds what was said.
type Mark struct {
	Call    CallID
	Subject Subject
	Turn    TurnID
	Kind    MarkKind
	At      time.Time
	Detail  string
}

// Observer receives marks for logs and latency numbers. Implementations must be safe for
// concurrent use and must not block.
type Observer interface {
	Mark(Mark)
}

// Token is a bearer token. It prints redacted. Create it with ParseToken.
type Token struct{ s string }

// ParseToken rejects empty tokens, tokens with white space or control characters and tokens over
// 16 KiB.
func ParseToken(s string) (Token, error) {
	if s == "" || len(s) > 16<<10 {
		return Token{}, errors.New("token is empty or too long")
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return Token{}, errors.New("token contains white space or a control character")
		}
	}
	return Token{s: s}, nil
}

// Reveal returns the token text for the one place that has to compare or parse it (a validator).
func (t Token) Reveal() string { return t.s }

// String is always "Token(redacted)".
func (Token) String() string { return "Token(redacted)" }

// GoString is always "Token(redacted)".
func (Token) GoString() string { return "Token(redacted)" }

// IsZero reports whether t was not made by ParseToken.
func (t Token) IsZero() bool { return t.s == "" }

// Identity is who a validated token belongs to.
type Identity interface {
	Subject() Subject
	// ExpiresAt is when the token stops being valid.
	ExpiresAt() time.Time
}

// NewIdentity makes an Identity.
func NewIdentity(subject Subject, expires time.Time) (Identity, error) {
	if subject.IsZero() {
		return nil, errors.New("identity: subject is required")
	}
	if expires.IsZero() {
		return nil, errors.New("identity: expiry is required")
	}
	return identity{subject: subject, expires: expires}, nil
}

type identity struct {
	subject Subject
	expires time.Time
}

func (i identity) Subject() Subject     { return i.subject }
func (i identity) ExpiresAt() time.Time { return i.expires }

// Sentinel errors of authentication and calls; match them with errors.Is.
var (
	// ErrUnauthorized means the token is missing, malformed, expired or not for this service.
	ErrUnauthorized = errors.New("call: unauthorized")
	// ErrTokenExpired and ErrWrongAudience say more about an ErrUnauthorized; a validator wraps both
	// (errors.Is matches either).
	ErrTokenExpired  = errors.New("call: token expired")
	ErrWrongAudience = errors.New("call: token is for another audience")
	// ErrForbidden means the person is known but not allowed to call.
	ErrForbidden = errors.New("call: forbidden")
	// ErrSessionNotFound means there is no call to resume (never existed, expired or another person's).
	ErrSessionNotFound = errors.New("call: session not found")
	// ErrCallEnded means the call is over.
	ErrCallEnded = errors.New("call: ended")
	// ErrBusy means the service holds as many calls as it allows.
	ErrBusy = errors.New("call: too many calls")
)

// TokenValidator checks a token and says whose it is. Implementations return an error that wraps
// ErrUnauthorized for every token they reject.
type TokenValidator interface {
	Validate(ctx context.Context, token Token) (Identity, error)
}

// Access decides which people may start a call (the per-person allow-list of ADR-0030). It returns
// an error that wraps ErrForbidden to refuse.
type Access interface {
	Authorize(ctx context.Context, subject Subject) error
}

// Tool describes a function the model may call. Tools are not part of v1; the port exists so that
// ADR-0032's trusted-service calls plug in without changing the session.
type Tool struct {
	Name        string
	Description string
	// Write marks a tool with side effects, which needs a spoken yes first.
	Write bool
}

// ToolCall is one request of the model to run a tool.
type ToolCall struct {
	Tool      string
	Arguments []byte
}

// ToolRunner lists and runs the tools a person may use. The implementation checks the per-person
// allow-list and sends the subject as the X-Authenticated-Subject header (ADR-0032). v1 only has
// NoTools.
type ToolRunner interface {
	Tools(ctx context.Context, subject Subject) ([]Tool, error)
	Run(ctx context.Context, subject Subject, call ToolCall) (result string, err error)
}

// NoTools is the ToolRunner of v1: nothing to offer, nothing to run.
func NoTools() ToolRunner { return noTools{} }

type noTools struct{}

func (noTools) Tools(context.Context, Subject) ([]Tool, error) { return nil, nil }
func (noTools) Run(context.Context, Subject, ToolCall) (string, error) {
	return "", errors.New("call: tools are not enabled")
}
