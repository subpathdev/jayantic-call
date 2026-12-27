// Package calltest holds fakes of the call domain's ports for tests of the domain, the transport
// and the end-to-end test. It is not used by the service itself.
package calltest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// Clock is a manual clock: time moves only with Advance.
type Clock struct {
	mu     sync.Mutex
	now    time.Time
	timers []timer
}

type timer struct {
	at time.Time
	ch chan time.Time
}

// NewClock starts at a fixed instant.
func NewClock() *Clock { return &Clock{now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)} }

// Now implements call.Clock.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After implements call.Clock; the channel fires when Advance passes the deadline.
func (c *Clock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.timers = append(c.timers, timer{at: c.now.Add(d), ch: ch})
	return ch
}

// Advance moves the time forward and fires the timers that are due, one step at a time so that code
// reacting to a timer sees the intermediate times.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var next *timer
		idx := -1
		for i := range c.timers {
			if !c.timers[i].at.After(target) && (next == nil || c.timers[i].at.Before(next.at)) {
				next, idx = &c.timers[i], i
			}
		}
		if next == nil {
			c.now = target
			c.mu.Unlock()
			return
		}
		fire := *next
		c.timers = append(c.timers[:idx], c.timers[idx+1:]...)
		if fire.at.After(c.now) {
			c.now = fire.at
		}
		c.mu.Unlock()
		fire.ch <- fire.at
		time.Sleep(2 * time.Millisecond) // let the woken goroutine run before the next step
	}
}

// STT is a Transcriber that returns Text (or Err) after Delay.
type STT struct {
	Text  string
	Err   error
	Delay time.Duration
	Calls atomic.Int32
	// LastLen is the byte length of the last utterance.
	LastLen atomic.Int64
	// LastCaller is the subject of the caller in the last context ("" without one).
	LastCaller atomic.Value
}

// Transcribe implements call.Transcriber.
func (s *STT) Transcribe(ctx context.Context, u call.PCM, _ call.Language) (string, error) {
	s.Calls.Add(1)
	s.LastLen.Store(int64(len(u.Bytes())))
	who := ""
	if c, ok := call.CallerFrom(ctx); ok {
		who = c.Subject().String()
	}
	s.LastCaller.Store(who)
	if err := sleep(ctx, s.Delay); err != nil {
		return "", err
	}
	return s.Text, s.Err
}

// LLM is a Chat that streams Answer word by word, Delay apart.
type LLM struct {
	Answer string
	Err    error
	Delay  time.Duration

	mu        sync.Mutex
	histories [][]call.Message
	Closed    atomic.Int32
}

// Stream implements call.Chat.
func (l *LLM) Stream(ctx context.Context, h []call.Message) (call.TokenStream, error) {
	l.mu.Lock()
	l.histories = append(l.histories, append([]call.Message(nil), h...))
	l.mu.Unlock()
	if l.Err != nil {
		return nil, l.Err
	}
	return &stream{l: l, ctx: ctx, words: strings.SplitAfter(l.Answer, " ")}, nil
}

// Histories returns the histories the model was asked with.
func (l *LLM) Histories() [][]call.Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]call.Message(nil), l.histories...)
}

type stream struct {
	l     *LLM
	ctx   context.Context
	words []string
	i     int
}

func (s *stream) Next() (string, error) {
	if err := sleep(s.ctx, s.l.Delay); err != nil {
		return "", err
	}
	if s.i >= len(s.words) {
		return "", io.EOF
	}
	s.i++
	return s.words[s.i-1], nil
}

func (s *stream) Close() error { s.l.Closed.Add(1); return nil }

// TTS is a Synthesizer: every sentence becomes 100 ms of silence per word at 22050 Hz.
type TTS struct {
	Delay time.Duration
	Err   error
	Calls atomic.Int32
}

// Synthesize implements call.Synthesizer.
func (t *TTS) Synthesize(ctx context.Context, text string, _ call.Language, _ call.Voice) (call.PCM, error) {
	t.Calls.Add(1)
	if err := sleep(ctx, t.Delay); err != nil {
		return call.PCM{}, err
	}
	if t.Err != nil {
		return call.PCM{}, t.Err
	}
	words := len(strings.Fields(text))
	return call.NewPCM(22050, make([]byte, 22050/10*2*words))
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Out records what a call tells its client. Clip blocks for ClipHold of real time (or until ctx
// ends), like a paced sender.
type Out struct {
	ClipHold time.Duration
	// PlayedFn answers Played; nil means "everything that was sent".
	PlayedFn func(call.TurnID) time.Duration

	mu     sync.Mutex
	events []string
	sent   map[call.TurnID]time.Duration
}

// Events returns the recorded events, e.g. "state listening", "transcript t1 hallo", "clip t1/0".
func (o *Out) Events() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.events...)
}

// Has reports whether an event with exactly this text was recorded.
func (o *Out) Has(ev string) bool {
	for _, e := range o.Events() {
		if e == ev {
			return true
		}
	}
	return false
}

func (o *Out) rec(format string, a ...any) {
	o.mu.Lock()
	o.events = append(o.events, fmt.Sprintf(format, a...))
	o.mu.Unlock()
}

// State implements call.Output.
func (o *Out) State(s call.State) { o.rec("state %s", s) }

// Transcript implements call.Output.
func (o *Out) Transcript(t call.TurnID, text string) { o.rec("transcript %s %s", t, text) }

// ReplyText implements call.Output.
func (o *Out) ReplyText(t call.TurnID, n int, text string) { o.rec("reply %s/%d %s", t, n, text) }

// Clip implements call.Output.
func (o *Out) Clip(ctx context.Context, c call.Clip) error {
	o.mu.Lock()
	if o.sent == nil {
		o.sent = map[call.TurnID]time.Duration{}
	}
	o.sent[c.Turn] += c.Audio.Duration()
	o.mu.Unlock()
	o.rec("clip %s/%d", c.Turn, c.Sentence)
	return sleep(ctx, o.ClipHold)
}

// Played implements call.Output.
func (o *Out) Played(t call.TurnID) time.Duration {
	if o.PlayedFn != nil {
		return o.PlayedFn(t)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.sent[t]
}

// TurnDone implements call.Output.
func (o *Out) TurnDone(t call.TurnID) { o.rec("done %s", t) }

// TurnCancelled implements call.Output.
func (o *Out) TurnCancelled(t call.TurnID) { o.rec("cancelled %s", t) }

// ToolEvent records "tool <name> <phase>".
func (o *Out) ToolEvent(_ call.TurnID, ev call.ToolEvent) { o.rec("tool %s %s", ev.Tool, ev.Phase) }

// TokenExpiring implements call.Output.
func (o *Out) TokenExpiring(in time.Duration) { o.rec("token-expiring %s", in) }

// Failure implements call.Output.
func (o *Out) Failure(f call.Failure) { o.rec("failure %s", f.Kind) }

// Bye implements call.Output.
func (o *Out) Bye(r call.EndReason) { o.rec("bye %s", r) }

// Marks is an Observer that keeps every mark.
type Marks struct {
	mu    sync.Mutex
	marks []call.Mark
}

// Mark implements call.Observer.
func (m *Marks) Mark(x call.Mark) {
	m.mu.Lock()
	m.marks = append(m.marks, x)
	m.mu.Unlock()
}

// All returns the marks so far.
func (m *Marks) All() []call.Mark {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]call.Mark(nil), m.marks...)
}

// Count counts the marks of a kind.
func (m *Marks) Count(k call.MarkKind) int {
	n := 0
	for _, x := range m.All() {
		if x.Kind == k {
			n++
		}
	}
	return n
}

// Validator accepts the tokens in its map and maps each to a subject and an expiry.
type Validator struct {
	mu     sync.Mutex
	tokens map[string]call.Identity
}

// NewValidator returns an empty Validator.
func NewValidator() *Validator { return &Validator{tokens: map[string]call.Identity{}} }

// Add makes token valid for subject until exp.
func (v *Validator) Add(token, subject string, exp time.Time) {
	s, err := call.ParseSubject(subject)
	if err != nil {
		panic(err)
	}
	id, err := call.NewIdentity(s, exp)
	if err != nil {
		panic(err)
	}
	v.mu.Lock()
	v.tokens[token] = id
	v.mu.Unlock()
}

// Validate implements call.TokenValidator.
func (v *Validator) Validate(_ context.Context, t call.Token) (call.Identity, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if id, ok := v.tokens[t.Reveal()]; ok {
		return id, nil
	}
	return nil, call.ErrUnauthorized
}

// Deny is an Access that refuses the listed subjects.
type Deny map[string]bool

// Authorize implements call.Access.
func (d Deny) Authorize(_ context.Context, s call.Subject) error {
	if d[s.String()] {
		return errors.Join(call.ErrForbidden, errors.New("denied in test"))
	}
	return nil
}

// Metrics records what the domain reports as call.Metrics.
type Metrics struct {
	mu sync.Mutex
	// Started, Resumed, Detached and Turns count the matching events.
	Started, Resumed, Detached, Turns, BargeIns int
	Ended                                       map[call.EndReason]int
	Durations                                   []time.Duration
	Stages                                      map[call.Stage][]time.Duration
	Stops                                       []time.Duration
	Renewals                                    map[bool]int
	Rejected                                    map[call.RejectReason]int
	BackendErrors                               map[[2]string]int
	// ToolCalls counts "<tool> <outcome>"; Confirmations counts the result.
	ToolCalls     map[string]int
	Confirmations map[call.ConfirmResult]int
}

// NewMetrics returns an empty recorder.
func NewMetrics() *Metrics {
	return &Metrics{Ended: map[call.EndReason]int{}, Stages: map[call.Stage][]time.Duration{}, Renewals: map[bool]int{},
		Rejected: map[call.RejectReason]int{}, BackendErrors: map[[2]string]int{},
		ToolCalls: map[string]int{}, Confirmations: map[call.ConfirmResult]int{}}
}

func (m *Metrics) with(f func()) { m.mu.Lock(); defer m.mu.Unlock(); f() }

// Get runs f with the recorder locked, so a test reads a consistent state.
func (m *Metrics) Get(f func(*Metrics)) { m.with(func() { f(m) }) }

// CallStarted implements call.Metrics.
func (m *Metrics) CallStarted() { m.with(func() { m.Started++ }) }

// CallResumed implements call.Metrics.
func (m *Metrics) CallResumed() { m.with(func() { m.Resumed++ }) }

// CallDetached implements call.Metrics.
func (m *Metrics) CallDetached() { m.with(func() { m.Detached++ }) }

// CallEnded implements call.Metrics.
func (m *Metrics) CallEnded(r call.EndReason, d time.Duration) {
	m.with(func() { m.Ended[r]++; m.Durations = append(m.Durations, d) })
}

// Turn implements call.Metrics.
func (m *Metrics) Turn() { m.with(func() { m.Turns++ }) }

// Stage implements call.Metrics.
func (m *Metrics) Stage(s call.Stage, d time.Duration) {
	m.with(func() { m.Stages[s] = append(m.Stages[s], d) })
}

// BargeIn implements call.Metrics.
func (m *Metrics) BargeIn(stop time.Duration) {
	m.with(func() { m.BargeIns++; m.Stops = append(m.Stops, stop) })
}

// TokenRenewal implements call.Metrics.
func (m *Metrics) TokenRenewal(ok bool) { m.with(func() { m.Renewals[ok]++ }) }

// UpgradeRejected implements call.Metrics.
func (m *Metrics) UpgradeRejected(r call.RejectReason) { m.with(func() { m.Rejected[r]++ }) }

// BackendError implements call.Metrics.
func (m *Metrics) BackendError(b call.Backend, k call.ErrorKind) {
	m.with(func() { m.BackendErrors[[2]string{b.String(), k.String()}]++ })
}

// ToolCall implements call.Metrics.
func (m *Metrics) ToolCall(tool call.ToolName, o call.ToolOutcome, _ time.Duration) {
	m.with(func() { m.ToolCalls[tool.String()+" "+o.String()]++ })
}

// Confirmation implements call.Metrics.
func (m *Metrics) Confirmation(r call.ConfirmResult) { m.with(func() { m.Confirmations[r]++ }) }
