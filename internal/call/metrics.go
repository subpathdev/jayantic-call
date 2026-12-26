package call

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"
)

// Metrics is the port through which the domain reports what it does, for counting and timing. An
// adapter (Prometheus) implements it. It never receives a call ID, a subject or any text, so an
// adapter cannot create high-cardinality series from it.
type Metrics interface {
	// CallStarted counts a new call; CallResumed a call taken over again after a connection drop.
	CallStarted()
	CallResumed()
	// CallDetached counts a connection that dropped while the call was kept for resumption.
	CallDetached()
	// CallEnded counts a finished call and how long it lasted.
	CallEnded(reason EndReason, duration time.Duration)
	// Turn counts a question that was transcribed.
	Turn()
	// Stage records the time from the last voiced frame of a question to a stage of its answer; for
	// StageHangover it is the time from that frame to the end-of-speech message.
	Stage(stage Stage, since time.Duration)
	// BargeIn counts an interruption and records how long the server needed to stop STT, model,
	// TTS and output after it learned about it.
	BargeIn(stop time.Duration)
	// TokenRenewal counts an in-band token renewal and whether it was accepted.
	TokenRenewal(accepted bool)
	// UpgradeRejected counts a connection that was refused before the WebSocket started.
	UpgradeRejected(reason RejectReason)
	// BackendError counts a failed request to a backend.
	BackendError(backend Backend, kind ErrorKind)
	// ToolCall counts a tool call by its outcome. tool is a name of the catalogue ("unknown" for
	// anything else), so the label stays small. took is the time of the call to the tool server, 0
	// for a call that never ran.
	ToolCall(tool ToolName, outcome ToolOutcome, took time.Duration)
	// Confirmation counts how a spoken confirmation ended.
	Confirmation(result ConfirmResult)
}

// NopMetrics returns a Metrics that discards everything.
func NopMetrics() Metrics { return nopMetrics{} }

type nopMetrics struct{}

func (nopMetrics) CallStarted()                                  {}
func (nopMetrics) CallResumed()                                  {}
func (nopMetrics) CallDetached()                                 {}
func (nopMetrics) CallEnded(EndReason, time.Duration)            {}
func (nopMetrics) Turn()                                         {}
func (nopMetrics) Stage(Stage, time.Duration)                    {}
func (nopMetrics) BargeIn(time.Duration)                         {}
func (nopMetrics) TokenRenewal(bool)                             {}
func (nopMetrics) UpgradeRejected(RejectReason)                  {}
func (nopMetrics) BackendError(Backend, ErrorKind)               {}
func (nopMetrics) ToolCall(ToolName, ToolOutcome, time.Duration) {}
func (nopMetrics) Confirmation(ConfirmResult)                    {}

// Stage is a point of a turn that is timed from the end of the question.
type Stage uint8

// The timed stages of a turn.
const (
	StageHangover   Stage = iota + 1 // last voiced frame to the end-of-speech message
	StageTranscript                  // ... to the transcript
	StageFirstToken                  // ... to the first model token
	StageFirstSynth                  // ... to the first sentence synthesised
	StageFirstAudio                  // ... to the first audio handed to the client (the headline number)
)

func (s Stage) String() string {
	switch s {
	case StageHangover:
		return "hangover"
	case StageTranscript:
		return "transcript"
	case StageFirstToken:
		return "first_token"
	case StageFirstSynth:
		return "first_synth"
	case StageFirstAudio:
		return "first_audio"
	}
	return "unknown"
}

// Stages returns every stage.
func Stages() []Stage {
	return []Stage{StageHangover, StageTranscript, StageFirstToken, StageFirstSynth, StageFirstAudio}
}

// RejectReason says why a connection was refused before the WebSocket started.
type RejectReason uint8

// The reasons an upgrade is refused.
const (
	RejectNoToken RejectReason = iota + 1
	RejectExpired
	RejectWrongAudience
	RejectInvalid // bad signature, unknown key, wrong issuer, wrong person ...
	RejectNotAllowed
	RejectUnavailable // the validator could not decide (for example the JWKS is unreachable)
)

func (r RejectReason) String() string {
	switch r {
	case RejectNoToken:
		return "no_token"
	case RejectExpired:
		return "expired"
	case RejectWrongAudience:
		return "wrong_audience"
	case RejectInvalid:
		return "invalid"
	case RejectNotAllowed:
		return "not_allowed"
	case RejectUnavailable:
		return "unavailable"
	}
	return "unknown"
}

// RejectReasons returns every reason.
func RejectReasons() []RejectReason {
	return []RejectReason{RejectNoToken, RejectExpired, RejectWrongAudience, RejectInvalid, RejectNotAllowed, RejectUnavailable}
}

// Backend names a backend of a turn.
type Backend uint8

// The backends.
const (
	BackendSTT Backend = iota + 1
	BackendLLM
	BackendTTS
)

func (b Backend) String() string {
	switch b {
	case BackendSTT:
		return "stt"
	case BackendLLM:
		return "llm"
	case BackendTTS:
		return "tts"
	}
	return "unknown"
}

// Backends returns every backend.
func Backends() []Backend { return []Backend{BackendSTT, BackendLLM, BackendTTS} }

// ErrorKind classifies a failed backend request.
type ErrorKind uint8

// The kinds of backend errors.
const (
	ErrorTimeout   ErrorKind = iota + 1 // a deadline or network timeout
	ErrorStatus                         // the backend answered with an error status
	ErrorCancelled                      // the request was cancelled while it ran
	ErrorOther                          // anything else (connection refused, reset, bad data)
)

func (k ErrorKind) String() string {
	switch k {
	case ErrorTimeout:
		return "timeout"
	case ErrorStatus:
		return "status"
	case ErrorCancelled:
		return "cancelled"
	case ErrorOther:
		return "other"
	}
	return "unknown"
}

// ErrorKinds returns every kind.
func ErrorKinds() []ErrorKind {
	return []ErrorKind{ErrorTimeout, ErrorStatus, ErrorCancelled, ErrorOther}
}

// statusCoder is implemented by errors that carry an HTTP status of a backend.
type statusCoder interface{ StatusCode() int }

// classify sorts a backend error into a kind.
func classify(err error) ErrorKind {
	var sc statusCoder
	var ne net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return ErrorCancelled
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return ErrorTimeout
	case errors.As(err, &sc):
		return ErrorStatus
	}
	return ErrorOther
}

// rejectReason sorts an Authenticate error into a reason.
func rejectReason(err error) RejectReason {
	switch {
	case errors.Is(err, ErrForbidden):
		return RejectNotAllowed
	case errors.Is(err, ErrTokenExpired):
		return RejectExpired
	case errors.Is(err, ErrWrongAudience):
		return RejectWrongAudience
	case errors.Is(err, ErrUnauthorized):
		return RejectInvalid
	}
	return RejectUnavailable
}

// turnMetrics turns the marks of a turn into stage timings. It is an Observer next to the logging one.
type turnMetrics struct {
	m Metrics

	mu    sync.Mutex
	turns map[turnKey]*turnClock
}

type turnKey struct {
	call CallID
	turn TurnID
}

type turnClock struct {
	speechEnd, bargeAt time.Time
}

func newTurnMetrics(m Metrics) Observer {
	return &turnMetrics{m: m, turns: map[turnKey]*turnClock{}}
}

func (t *turnMetrics) Mark(mk Mark) {
	if mk.Turn.IsZero() {
		return
	}
	key := turnKey{mk.Call, mk.Turn}
	t.mu.Lock()
	c := t.turns[key]
	if c == nil {
		c = &turnClock{}
		t.turns[key] = c
	}
	var stage Stage
	var d time.Duration
	var bargeStop bool
	switch mk.Kind {
	case MarkSpeechEnd:
		c.speechEnd = mk.At
	case MarkEndpoint:
		// zero means the client did not report its hangover
		if stage, d = t.since(c, StageHangover, mk.At); d <= 0 {
			stage = 0
		}
	case MarkTranscript:
		stage, d = t.since(c, StageTranscript, mk.At)
		defer t.m.Turn()
	case MarkFirstToken:
		stage, d = t.since(c, StageFirstToken, mk.At)
	case MarkFirstSynth:
		stage, d = t.since(c, StageFirstSynth, mk.At)
	case MarkFirstAudio:
		stage, d = t.since(c, StageFirstAudio, mk.At)
	case MarkBargeDetected:
		c.bargeAt = mk.At
	case MarkCancelDone:
		if !c.bargeAt.IsZero() {
			d, bargeStop = mk.At.Sub(c.bargeAt), true
		}
	case MarkState:
		if strings.HasSuffix(mk.Detail, ">listening") || strings.HasSuffix(mk.Detail, ">confirming") {
			delete(t.turns, key)
		}
	}
	t.mu.Unlock()
	if stage != 0 {
		t.m.Stage(stage, d)
	}
	if bargeStop {
		t.m.BargeIn(d)
	}
}

// since returns the stage and the time from the end of speech, or no stage if the turn has no
// end-of-speech mark (the service's own announcements).
func (t *turnMetrics) since(c *turnClock, s Stage, at time.Time) (Stage, time.Duration) {
	if c.speechEnd.IsZero() {
		return 0, 0
	}
	return s, at.Sub(c.speechEnd)
}

type multiObserver []Observer

func (m multiObserver) Mark(mk Mark) {
	for _, o := range m {
		o.Mark(mk)
	}
}
