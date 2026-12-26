package call

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PCM is mono 16-bit little-endian audio at one sample rate. Create it with NewPCM.
type PCM struct {
	rate int
	data []byte
}

// NewPCM checks that rate is positive and data holds whole 16-bit samples. The data is not copied.
func NewPCM(rate int, data []byte) (PCM, error) {
	if rate <= 0 {
		return PCM{}, fmt.Errorf("pcm: rate %d must be positive", rate)
	}
	if len(data)%2 != 0 {
		return PCM{}, errors.New("pcm: odd number of bytes")
	}
	return PCM{rate: rate, data: data}, nil
}

// Rate is the sample rate in Hz.
func (p PCM) Rate() int { return p.rate }

// Bytes is the raw s16le data. Callers must not modify it.
func (p PCM) Bytes() []byte { return p.data }

// IsZero reports whether p was not made by NewPCM.
func (p PCM) IsZero() bool { return p.rate == 0 }

// Duration is the playing time.
func (p PCM) Duration() time.Duration {
	if p.rate == 0 {
		return 0
	}
	return time.Duration(len(p.data)/2) * time.Second / time.Duration(p.rate)
}

// Language is a two-letter ISO 639-1 code such as "de". Create it with ParseLanguage.
type Language struct{ s string }

// ParseLanguage accepts exactly two lower-case ASCII letters.
func ParseLanguage(s string) (Language, error) {
	if len(s) != 2 || s[0] < 'a' || s[0] > 'z' || s[1] < 'a' || s[1] > 'z' {
		return Language{}, fmt.Errorf("language %q is not a two-letter code", s)
	}
	return Language{s: s}, nil
}

// String is the code, or "" for the zero value.
func (l Language) String() string { return l.s }

// IsZero reports whether l was not made by ParseLanguage.
func (l Language) IsZero() bool { return l.s == "" }

// stillThere is the question asked after a minute of silence.
func (l Language) stillThere() string {
	if l.s == "de" {
		return "Bist du noch da?"
	}
	return "Are you still there?"
}

// Voice names a text-to-speech voice. The zero value means "let the speech backend choose".
type Voice struct{ s string }

// ParseVoice accepts 1 to 64 characters of letters, digits, '.', '_', '-' and ':'.
func ParseVoice(s string) (Voice, error) {
	if s == "" || len(s) > 64 {
		return Voice{}, fmt.Errorf("voice must be 1 to 64 characters, got %d", len(s))
	}
	for _, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-:", r)
		if !ok {
			return Voice{}, errors.New("voice contains an unsupported character")
		}
	}
	return Voice{s: s}, nil
}

// String is the voice name, or "" for the zero value.
func (v Voice) String() string { return v.s }

// IsZero reports whether v is the zero value (no voice chosen).
func (v Voice) IsZero() bool { return v.s == "" }

// Subject is the stable identity of a person (the token's "sub"). Create it with ParseSubject.
type Subject struct{ s string }

// ParseSubject accepts 1 to 255 printable characters without white space.
func ParseSubject(s string) (Subject, error) {
	if s == "" || len(s) > 255 {
		return Subject{}, fmt.Errorf("subject must be 1 to 255 characters, got %d", len(s))
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return Subject{}, errors.New("subject contains white space or a control character")
		}
	}
	return Subject{s: s}, nil
}

// String is the subject, or "" for the zero value.
func (s Subject) String() string { return s.s }

// IsZero reports whether s was not made by ParseSubject.
func (s Subject) IsZero() bool { return s.s == "" }

// CallID names one call and is the key to resume it. It is a bearer of the right to resume (together
// with a valid token for the same subject), so it is random and not guessable. Create it with
// GenerateCallID or ParseCallID.
type CallID struct{ s string }

// GenerateCallID returns a fresh random ID (128 bits, hex).
func GenerateCallID() (CallID, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return CallID{}, fmt.Errorf("call id: %w", err)
	}
	return CallID{s: hex.EncodeToString(b[:])}, nil
}

// ParseCallID accepts exactly 32 lower-case hex characters.
func ParseCallID(s string) (CallID, error) {
	if len(s) != 32 {
		return CallID{}, errors.New("call id must be 32 hex characters")
	}
	for _, r := range s {
		if r < '0' || r > '9' && r < 'a' || r > 'f' {
			return CallID{}, errors.New("call id must be lower-case hex")
		}
	}
	return CallID{s: s}, nil
}

// String is the ID, or "" for the zero value.
func (c CallID) String() string { return c.s }

// IsZero reports whether c was not made by GenerateCallID or ParseCallID.
func (c CallID) IsZero() bool { return c.s == "" }

// TurnID names one question and its answer within a call, counting from 1.
type TurnID struct{ n uint32 }

// ParseTurnID makes a TurnID from its wire number; 0 is not a turn.
func ParseTurnID(n uint32) (TurnID, error) {
	if n == 0 {
		return TurnID{}, errors.New("turn id must be positive")
	}
	return TurnID{n: n}, nil
}

// Seq is the wire number (0 for the zero value).
func (t TurnID) Seq() uint32 { return t.n }

// String is "t<n>", or "t-" for the zero value.
func (t TurnID) String() string {
	if t.n == 0 {
		return "t-"
	}
	return fmt.Sprintf("t%d", t.n)
}

// IsZero reports whether t names no turn.
func (t TurnID) IsZero() bool { return t.n == 0 }

// State is where a call is in the design's state machine. It is a closed set (kept as an enum: it
// carries no rule or secret of its own; the rules are in CanGo).
type State uint8

// The states of a call. Connecting is the transport's business (before the call exists). Confirming
// is the wait for the user's yes or no to a write tool's read-back.
const (
	Idle State = iota
	Listening
	Hearing
	Thinking
	Speaking
	Interrupted
	Reconnecting
	Confirming
)

func (s State) String() string {
	switch s {
	case Idle:
		return "idle"
	case Listening:
		return "listening"
	case Hearing:
		return "hearing"
	case Thinking:
		return "thinking"
	case Speaking:
		return "speaking"
	case Interrupted:
		return "interrupted"
	case Reconnecting:
		return "reconnecting"
	case Confirming:
		return "confirming"
	}
	return fmt.Sprintf("state(%d)", uint8(s))
}

// CanGo reports whether the design allows the transition s to next. Listening to Thinking is the
// service's own question ("still there?"), which has no utterance.
func (s State) CanGo(next State) bool {
	switch s {
	case Idle:
		return next == Listening
	case Listening:
		return next == Hearing || next == Thinking || next == Idle || next == Reconnecting
	case Hearing:
		return next == Thinking || next == Listening || next == Idle || next == Reconnecting || next == Confirming
	case Thinking:
		return next == Speaking || next == Interrupted || next == Listening || next == Idle || next == Reconnecting
	case Speaking:
		return next == Listening || next == Interrupted || next == Idle || next == Reconnecting || next == Confirming
	case Interrupted:
		return next == Hearing || next == Listening || next == Idle || next == Reconnecting
	case Reconnecting:
		return next == Listening || next == Idle
	case Confirming:
		return next == Hearing || next == Listening || next == Idle || next == Reconnecting
	}
	return false
}

// Role says who wrote a Message.
type Role uint8

// The roles of a chat history.
const (
	RoleSystem Role = iota + 1
	RoleUser
	RoleAssistant
	RoleTool // the result of a tool call (turn-local, never kept in the call history)
)

func (r Role) String() string {
	switch r {
	case RoleSystem:
		return "system"
	case RoleUser:
		return "user"
	case RoleAssistant:
		return "assistant"
	case RoleTool:
		return "tool"
	}
	return "unknown"
}

// Message is one entry of the chat history. An assistant message may carry the tool calls the model
// made; a tool message carries the result of the call named by CallID. Both exist only inside one
// turn: the call history keeps the spoken text only (plain data, kept: no rule of its own).
type Message struct {
	Role   Role
	Text   string
	Calls  []ToolCall
	CallID string
}

func trimText(s string) string { return strings.TrimSpace(s) }
