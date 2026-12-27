package call

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SessionConfig holds the settings of one call's session: a plain settings struct (kept: no rule of
// its own; NewSession validates it).
type SessionConfig struct {
	Call    CallID
	Subject Subject
	// Caller is who tools are called for; it must be Subject's. Nil means a caller without a token.
	Caller Caller
	Lang   Language
	Voice  Voice

	SystemPrompt string
	// MaxHistory caps the messages sent to the model (0 keeps all).
	MaxHistory int
	Chunker    ChunkerOptions
	// Lookahead is how many sentences may be synthesised ahead of the one being sent; the model
	// stream is not read while the queue is full, so a barge-in wastes little work. 0 means 2.
	Lookahead int
	// InputRate is the sample rate of the microphone frames (16000).
	InputRate int
	// MaxUtterance ends an utterance that runs this long (0 means 30 s).
	MaxUtterance time.Duration
	// MinUtterance drops an utterance shorter than this without asking the model (0 means 200 ms).
	MinUtterance time.Duration

	// ToolPrompt is added to the system prompt for a person who has tools.
	ToolPrompt string
	// ToolTimeout bounds one tool call (0 means 15 s); ConfirmTimeout is how long a read-back waits
	// for the user's answer before it counts as no (0 means 30 s); MaxToolRounds is how many times
	// the model may call tools within one turn (0 means 4).
	ToolTimeout, ConfirmTimeout time.Duration
	MaxToolRounds               int
	// Location is the time zone of the date a person with tools is told (nil means UTC).
	Location *time.Location
}

// SessionDeps are the ports a Session needs.
type SessionDeps struct {
	Transcriber Transcriber
	Chat        Chat
	Synthesizer Synthesizer
	Output      Output
	Clock       Clock
	Observer    Observer
	Metrics     Metrics // optional
	// Tools and ToolChat give the model tools; both are optional. Without them a call is chat only.
	Tools    ToolRunner
	ToolChat ToolChat
}

// Session is one call's state machine and its use cases. All methods that come from the client
// (Audio, SpeechStarted, SpeechCancelled, SpeechEnded, Interrupt) must be called from one goroutine,
// in the order the client sent them.
type Session interface {
	// State is the current state.
	State() State
	// Audio adds a microphone frame to the utterance while the state is Hearing; otherwise it is
	// dropped. An utterance that reaches MaxUtterance is ended by the session itself.
	Audio(frame []byte)
	// SpeechStarted is the client VAD's speech.start. While the assistant is thinking or speaking it
	// is an implicit barge-in: STT, model and TTS are cancelled, queued sentences are dropped and the
	// history keeps what the output estimates was heard. It returns when everything is cancelled.
	SpeechStarted()
	// SpeechCancelled says the speech was too short to be an utterance.
	SpeechCancelled()
	// SpeechEnded is the client VAD's speech.end; voiceEnd is when the last voiced frame was captured.
	SpeechEnded(voiceEnd time.Time)
	// Interrupt is the client's barge-in message for a turn: playback already stopped, played is how
	// much of the answer it played. The history keeps the whole sentences within played. An interrupt
	// for an older turn is ignored; for the last finished turn it only corrects the history.
	Interrupt(turn TurnID, played time.Duration)
	// Announce speaks the "still there?" question if the session is listening and quiet.
	Announce()
	// Suspend cancels a running turn and parks the session as Reconnecting (the connection is gone).
	Suspend()
	// Resume brings a parked session back to Listening.
	Resume()
	// IdleSince is when the session started listening; ok is false while it is busy.
	IdleSince() (since time.Time, ok bool)
	// History is a copy of the chat history without the system prompt.
	History() []Message
	// LastTurn is the newest turn (zero before the first).
	LastTurn() TurnID
	// Drain waits until no turn is running.
	Drain(ctx context.Context) error
	// Close cancels a running turn, waits for it and ends the session.
	Close()
}

// NewSession starts a session in the Listening state.
func NewSession(cfg SessionConfig, d SessionDeps) (Session, error) {
	if cfg.Lang.IsZero() {
		return nil, errors.New("call: language is required")
	}
	if cfg.InputRate <= 0 {
		return nil, errors.New("call: input rate must be positive")
	}
	if d.Transcriber == nil || d.Chat == nil || d.Synthesizer == nil || d.Output == nil || d.Clock == nil || d.Observer == nil {
		return nil, errors.New("call: every dependency is required")
	}
	if cfg.Caller == nil {
		cfg.Caller = tokenless{subject: cfg.Subject}
	} else if cfg.Caller.Subject() != cfg.Subject {
		return nil, errors.New("call: caller is another person than the subject")
	}
	if d.Metrics == nil {
		d.Metrics = NopMetrics()
	}
	if cfg.MaxUtterance <= 0 {
		cfg.MaxUtterance = 30 * time.Second
	}
	if cfg.MinUtterance <= 0 {
		cfg.MinUtterance = 200 * time.Millisecond
	}
	if cfg.ToolTimeout <= 0 {
		cfg.ToolTimeout = 15 * time.Second
	}
	if cfg.ConfirmTimeout <= 0 {
		cfg.ConfirmTimeout = 30 * time.Second
	}
	if cfg.MaxToolRounds <= 0 {
		cfg.MaxToolRounds = 4
	}
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	if d.Tools == nil {
		d.Tools = NoTools()
	}
	s := &session{cfg: cfg, d: d, state: Idle}
	s.mu.Lock()
	s.transition(TurnID{}, Listening)
	s.mu.Unlock()
	return s, nil
}

type session struct {
	cfg SessionConfig
	d   SessionDeps

	mu     sync.Mutex
	state  State
	since  time.Time // when Listening began
	hist   []Message
	turn   *turn
	recent *finished
	// pending is the write call that waits for the user's yes (state Confirming, or Hearing the
	// answer to it).
	pending *pending
	buf     []byte // utterance while Hearing
	last    uint32
}

// finished remembers the last completed answer so a late interrupt can correct the history.
type finished struct {
	id    TurnID
	clips []spoken
	text  string
}

// turn is one question and its answer. Its context is cancelled on barge-in, suspend or Close.
type turn struct {
	id       TurnID
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{} // closed when every goroutine of the turn has returned
	wg       sync.WaitGroup
	announce string // set for the service's own question

	mu    sync.Mutex
	clips []spoken
	ask   *pending // the confirmation this turn asks for or answers, until it is decided or handed over

	// askSent is set once the read-back (the sentence marked ask) was sent to the client.
	askSent atomic.Bool

	firstAudio sync.Once
	firstSynth sync.Once
}

func (t *turn) startedPlaying(text string, dur time.Duration) {
	t.mu.Lock()
	t.clips = append(t.clips, spoken{text: text, dur: dur})
	t.mu.Unlock()
}

func (t *turn) spokenClips() []spoken {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]spoken(nil), t.clips...)
}

type item struct {
	idx   int
	ask   bool
	text  string
	ready chan struct{}
	clip  PCM
	err   error
}

func (s *session) mark(t TurnID, k MarkKind, at time.Time, detail string) {
	s.d.Observer.Mark(Mark{Call: s.cfg.Call, Subject: s.cfg.Subject, Turn: t, Kind: k, At: at, Detail: detail})
}

func (s *session) markNow(t TurnID, k MarkKind, detail string) {
	s.mark(t, k, s.d.Clock.Now(), detail)
}

// transition changes the state if the design allows it. Callers hold s.mu.
func (s *session) transition(t TurnID, to State) {
	if !s.state.CanGo(to) {
		s.markNow(t, MarkError, fmt.Sprintf("illegal transition %s>%s", s.state, to))
		return
	}
	s.markNow(t, MarkState, fmt.Sprintf("%s>%s", s.state, to))
	s.state = to
	if to == Listening {
		s.since = s.d.Clock.Now()
	}
	s.d.Output.State(to)
}

func (s *session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *session) IdleSince() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.since, s.state == Listening && s.turn == nil
}

func (s *session) LastTurn() TurnID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return TurnID{n: s.last}
}

func (s *session) History() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message(nil), s.hist...)
}

func (s *session) Audio(frame []byte) {
	s.mu.Lock()
	if s.state != Hearing {
		s.mu.Unlock()
		return
	}
	s.buf = append(s.buf, frame...)
	full := len(s.buf) >= int(s.cfg.MaxUtterance/time.Second)*s.cfg.InputRate*2
	s.mu.Unlock()
	if full {
		s.SpeechEnded(s.d.Clock.Now())
	}
}

func (s *session) SpeechStarted() {
	s.mu.Lock()
	switch s.state {
	case Listening, Interrupted:
		s.buf = s.buf[:0]
		s.transition(TurnID{}, Hearing)
		s.mu.Unlock()
	case Confirming:
		// The user answers the read-back (the question was sent completely). The wait's timer stops
		// until the utterance is decided.
		s.disarmConfirm(s.pending)
		s.buf = s.buf[:0]
		s.transition(s.pending.turn, Hearing)
		s.mu.Unlock()
	case Thinking, Speaking:
		t := s.turn
		s.turn = nil
		s.transition(t.id, Interrupted)
		s.mu.Unlock()
		s.cancelTurn(t, nil)
		s.mu.Lock()
		s.buf = s.buf[:0]
		s.transition(t.id, Hearing)
		s.mu.Unlock()
	default:
		s.mu.Unlock()
	}
}

func (s *session) Interrupt(id TurnID, played time.Duration) {
	s.mu.Lock()
	if t := s.turn; t != nil && t.id == id {
		s.turn = nil
		s.transition(t.id, Interrupted)
		s.mu.Unlock()
		s.cancelTurn(t, &played)
		s.mu.Lock()
		s.transition(t.id, Listening)
		s.mu.Unlock()
		return
	}
	defer s.mu.Unlock()
	if p := s.pending; p != nil && p.turn == id && !s.heardQuestion(id, played) {
		// The user cut the question off: that is a no. The history keeps what was heard of it.
		inConfirming := s.state == Confirming
		s.dropPending(ConfirmInterrupted)
		if inConfirming {
			s.transition(id, Listening)
		}
	}
	if r := s.recent; r != nil && r.id == id {
		s.recent = nil
		s.amendLast(r, played)
	}
}

// confirmGrace is how much of a read-back's end may be missing from what the client says it played
// before the user counts as having cut the question off: the pacing sends up to 400 ms ahead, so a
// user who answers right after the question may still have its last words queued.
const confirmGrace = 400 * time.Millisecond

// heardQuestion reports whether played covers the read-back of turn id (all but its last moment).
// Callers hold s.mu.
func (s *session) heardQuestion(id TurnID, played time.Duration) bool {
	r := s.recent
	if r == nil || r.id != id {
		return false
	}
	var total time.Duration
	for _, c := range r.clips {
		total += c.dur
	}
	return played+confirmGrace >= total
}

// amendLast cuts the last assistant message down to what was played. Callers hold s.mu.
func (s *session) amendLast(r *finished, played time.Duration) {
	n := len(s.hist)
	if n == 0 || s.hist[n-1].Role != RoleAssistant || s.hist[n-1].Text != r.text {
		return
	}
	heard := heardSentences(r.clips, played)
	if len(heard) == len(r.clips) {
		return
	}
	if len(heard) == 0 {
		s.hist = s.hist[:n-1]
	} else {
		s.hist[n-1].Text = strings.Join(heard, " ")
	}
	s.markNow(r.id, MarkHeard, fmt.Sprintf("%d of %d sentences", len(heard), len(r.clips)))
}

// cancelTurn stops a turn everywhere, then fixes the history. played is what the client reported, or
// nil to use the output's estimate. Called without s.mu.
func (s *session) cancelTurn(t *turn, played *time.Duration) {
	s.markNow(t.id, MarkBargeDetected, "")
	var p time.Duration
	if played != nil {
		p = *played
	} else {
		p = s.d.Output.Played(t.id)
	}
	t.cancel()
	<-t.done
	s.cancelAsk(t)
	s.markNow(t.id, MarkCancelDone, "")
	s.d.Output.TurnCancelled(t.id)

	s.mu.Lock()
	defer s.mu.Unlock()
	if t.announce == "" {
		s.keepHeard(t.id, heardSentences(t.spokenClips(), p))
	}
}

func (s *session) SpeechCancelled() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == Hearing {
		s.buf = s.buf[:0]
		s.backFromHearing()
	}
}

// backFromHearing ends an utterance that did not count: back to waiting for the answer if one is
// pending, otherwise to Listening. Callers hold s.mu.
func (s *session) backFromHearing() {
	if p := s.pending; p != nil {
		s.transition(p.turn, Confirming)
		s.armConfirm(p)
		return
	}
	s.transition(TurnID{}, Listening)
}

// cancelAsk accounts for a confirmation that a cancelled turn was asking for or answering.
func (s *session) cancelAsk(t *turn) {
	if p := t.pendingAsk(); p != nil {
		t.setAsk(nil)
		s.mu.Lock()
		s.confirmDone(t.id, p, ConfirmInterrupted)
		s.mu.Unlock()
	}
}

func (s *session) SpeechEnded(voiceEnd time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != Hearing {
		return
	}
	data := s.buf
	s.buf = nil
	utt, err := NewPCM(s.cfg.InputRate, data[:len(data)&^1])
	if err != nil || utt.Duration() < s.cfg.MinUtterance {
		s.backFromHearing()
		return
	}
	t := s.newTurn("")
	s.transition(t.id, Thinking)
	if p := s.pending; p != nil {
		s.pending = nil
		t.ask = p
		go s.runConfirm(t, utt, voiceEnd, p)
		return
	}
	go s.run(t, utt, voiceEnd)
}

// newTurn makes the next turn and makes it current. Callers hold s.mu.
func (s *session) newTurn(announce string) *turn {
	s.last++
	ctx, cancel := context.WithCancel(WithCaller(context.Background(), s.cfg.Caller))
	t := &turn{id: TurnID{n: s.last}, ctx: ctx, cancel: cancel, done: make(chan struct{}), announce: announce}
	s.turn = t
	return t
}

func (s *session) Announce() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != Listening || s.turn != nil {
		return
	}
	t := s.newTurn(s.cfg.Lang.stillThere())
	s.transition(t.id, Thinking)
	go s.run(t, PCM{}, time.Time{})
}

func (s *session) Suspend() {
	s.mu.Lock()
	if s.state == Idle || s.state == Reconnecting {
		s.mu.Unlock()
		return
	}
	t := s.turn
	s.turn = nil
	s.buf = nil
	s.dropPending(ConfirmInterrupted)
	s.transition(TurnID{}, Reconnecting)
	s.mu.Unlock()
	if t != nil {
		s.cancelTurn(t, nil)
	}
}

func (s *session) Resume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == Reconnecting {
		s.transition(TurnID{}, Listening)
	}
}

func (s *session) Drain(ctx context.Context) error {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		s.mu.Lock()
		idle := s.turn == nil && s.state != Thinking && s.state != Speaking && s.state != Interrupted
		s.mu.Unlock()
		if idle {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (s *session) Close() {
	s.mu.Lock()
	t := s.turn
	s.turn = nil
	s.buf = nil
	s.dropPending(ConfirmInterrupted)
	if s.state != Idle {
		s.transition(TurnID{}, Idle)
	}
	s.mu.Unlock()
	if t != nil {
		t.cancel()
		<-t.done
		s.cancelAsk(t)
	}
}

// keepHeard stores the assistant message made of the heard sentences. Callers hold s.mu.
func (s *session) keepHeard(id TurnID, heard []string) {
	s.markNow(id, MarkHeard, fmt.Sprintf("%d sentences", len(heard)))
	if len(heard) == 0 {
		return
	}
	text := strings.Join(heard, " ")
	s.hist = trimHistory(append(s.hist, Message{Role: RoleAssistant, Text: text}), s.cfg.MaxHistory)
}

// finish ends a turn that ran to the end (nobody interrupted it).
func (s *session) finish(t *turn) { s.finishTurn(t, nil) }

func (s *session) fail(t *turn, kind FailureKind, backend Backend, stage string, err error) {
	s.d.Metrics.BackendError(backend, classify(err))
	s.markNow(t.id, MarkError, stage+": "+err.Error())
	s.d.Output.Failure(Failure{Kind: kind, Message: stage + " failed"})
}

// enqueue starts speaking a sentence in the background and queues it in order.
func (s *session) enqueue(t *turn, queue chan<- *item, idx int, text string, ask bool) {
	s.markNow(t.id, MarkSentence, "")
	s.d.Output.ReplyText(t.id, idx, text)
	it := &item{idx: idx, ask: ask, text: text, ready: make(chan struct{})}
	// Queue first, synthesise after: while the queue is full the sentence waits here, so at most
	// the lookahead (plus the one being sent) is ever synthesised and a barge-in wastes little.
	select {
	case queue <- it:
	case <-t.ctx.Done():
		return
	}
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		defer close(it.ready)
		it.clip, it.err = s.d.Synthesizer.Synthesize(t.ctx, text, s.cfg.Lang, s.cfg.Voice)
		if it.err == nil && idx == 0 {
			t.firstSynth.Do(func() { s.markNow(t.id, MarkFirstSynth, "") })
		}
	}()
}

// send hands the queued sentences to the output in order.
func (s *session) send(t *turn, queue <-chan *item) {
	for it := range queue {
		select {
		case <-it.ready:
		case <-t.ctx.Done():
			return
		}
		if it.err != nil {
			if t.ctx.Err() == nil {
				s.fail(t, FailSpeechSynthesis, BackendTTS, "tts", it.err)
			}
			continue
		}
		if t.ctx.Err() != nil {
			return
		}
		s.startSpeaking(t)
		t.firstAudio.Do(func() { s.markNow(t.id, MarkFirstAudio, "") })
		t.startedPlaying(it.text, it.clip.Duration())
		if err := s.d.Output.Clip(t.ctx, Clip{Turn: t.id, Sentence: it.idx, Audio: it.clip}); err != nil {
			if t.ctx.Err() == nil {
				s.markNow(t.id, MarkError, "output: "+err.Error())
			}
			return
		}
		if it.ask {
			t.askSent.Store(true)
		}
	}
}

func (s *session) startSpeaking(t *turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn == t && s.state == Thinking {
		s.transition(t.id, Speaking)
	}
}
