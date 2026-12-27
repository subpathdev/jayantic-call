package call

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Settings are the service-wide limits and prompts: a plain settings struct (kept: no rule of its
// own; NewService fills the defaults).
type Settings struct {
	// MaxCall ends a call this long after it started (default 30 min). The gateway checks the token
	// at the upgrade only, so this is what bounds a call whose access was revoked.
	MaxCall time.Duration
	// ResumeWindow keeps a call whose connection dropped (default 60 s).
	ResumeWindow time.Duration
	// IdleCheck is the silence after which the service asks "still there?" (default 60 s; negative
	// turns the idle checks off). IdleEnd ends the call after this much silence (default 2 min).
	IdleCheck, IdleEnd time.Duration
	// TokenWarn is how long before expiry the client is asked for a new token (default 60 s);
	// TokenGrace is how long after expiry the call survives without one (default 15 s).
	TokenWarn, TokenGrace time.Duration
	// MaxCalls bounds the calls held at once, including parked ones (default 8).
	MaxCalls int

	SystemPrompt string
	MaxHistory   int
	Chunker      ChunkerOptions
	Lookahead    int
	InputRate    int
	MaxUtterance time.Duration

	// ToolPrompt is added to the system prompt of a person who has tools. ToolTimeout bounds one tool
	// call (default 15 s); ConfirmTimeout is how long a read-back waits for an answer (default 30 s);
	// MaxToolRounds bounds the model's tool rounds in one turn (default 4).
	ToolPrompt                  string
	ToolTimeout, ConfirmTimeout time.Duration
	MaxToolRounds               int
	// Location is the time zone in which the model is told today's date (default UTC).
	Location *time.Location
}

func (s Settings) withDefaults() Settings {
	def := func(v *time.Duration, d time.Duration) {
		if *v == 0 {
			*v = d
		}
	}
	def(&s.MaxCall, 30*time.Minute)
	def(&s.ResumeWindow, 60*time.Second)
	def(&s.IdleCheck, 60*time.Second)
	def(&s.IdleEnd, 2*time.Minute)
	def(&s.TokenWarn, 60*time.Second)
	def(&s.TokenGrace, 15*time.Second)
	if s.MaxCalls <= 0 {
		s.MaxCalls = 8
	}
	if s.InputRate <= 0 {
		s.InputRate = 16000
	}
	return s
}

// Deps are the ports the Service needs.
type Deps struct {
	Transcriber Transcriber
	Chat        Chat
	Synthesizer Synthesizer
	Validator   TokenValidator
	Access      Access
	Tools       ToolRunner // optional; NoTools by default
	ToolChat    ToolChat   // optional: the model with tools; without it calls have no tools
	Warmer      Warmer     // optional: runs when a new call starts
	Clock       Clock
	Observer    Observer
	Metrics     Metrics // optional; NopMetrics by default
}

// OpenRequest asks for a new call or the resumption of one (plain data, kept: no rule of its own).
type OpenRequest struct {
	Identity Identity
	Lang     Language
	Voice    Voice
	// Resume is the call to continue; the zero value starts a new call.
	Resume CallID
	Output Output
}

// Limits are the call's bounds, told to the client.
type Limits struct {
	MaxCall      time.Duration
	ResumeWindow time.Duration
}

// Service is the call use cases: who may call, starting and resuming calls, shutting down.
type Service interface {
	// Authenticate validates a token and checks the allow-list.
	Authenticate(ctx context.Context, token Token) (Identity, error)
	// Open starts a call, or resumes one that is parked or still attached to a dead connection. A new
	// call ends an older call of the same person (ErrSessionNotFound if the call to resume does not
	// belong to this person or is gone).
	Open(ctx context.Context, req OpenRequest) (Call, error)
	// Active is the number of calls held, parked ones included.
	Active() int
	// Shutdown ends every call.
	Shutdown()
}

// Call is one connection's handle on a call. After the connection was replaced by a resume, or the
// call ended, the methods do nothing.
type Call interface {
	ID() CallID
	Subject() Subject
	Resumed() bool
	// LastTurn is the newest turn the service has made.
	LastTurn() TurnID
	Limits() Limits
	Audio(frame []byte)
	SpeechStarted()
	SpeechEnded(voiceEnd time.Time)
	SpeechCancelled()
	Interrupt(turn TurnID, played time.Duration)
	// Renew replaces the token's expiry with a new token of the same person.
	Renew(ctx context.Context, token Token) error
	// Detach says the connection is gone: the call is parked for the resume window.
	Detach()
	// Bye ends the call at the client's wish.
	Bye()
	// Done is closed when the call is over.
	Done() <-chan struct{}
	// EndReason is why the call ended (zero while it runs).
	EndReason() EndReason
}

// NewService returns the call Service.
func NewService(set Settings, d Deps) (Service, error) {
	if d.Transcriber == nil || d.Chat == nil || d.Synthesizer == nil || d.Validator == nil || d.Access == nil ||
		d.Clock == nil || d.Observer == nil {
		return nil, errors.New("call: every dependency is required")
	}
	if d.Tools == nil {
		d.Tools = NoTools()
	}
	if d.Metrics == nil {
		d.Metrics = NopMetrics()
	}
	d.Observer = multiObserver{d.Observer, newTurnMetrics(d.Metrics)}
	ctx, cancel := context.WithCancel(context.Background())
	return &service{set: set.withDefaults(), d: d, ctx: ctx, stop: cancel,
		calls: map[CallID]*callState{}, bySubject: map[Subject]*callState{}}, nil
}

type service struct {
	set  Settings
	d    Deps
	ctx  context.Context // cancelled by Shutdown; the warm-up runs under it
	stop context.CancelFunc

	mu        sync.Mutex
	calls     map[CallID]*callState
	bySubject map[Subject]*callState
	closing   bool
}

func (s *service) Authenticate(ctx context.Context, token Token) (Identity, error) {
	id, err := s.authenticate(ctx, token)
	if err != nil {
		if token.IsZero() {
			s.d.Metrics.UpgradeRejected(RejectNoToken)
		} else {
			s.d.Metrics.UpgradeRejected(rejectReason(err))
		}
	}
	return id, err
}

func (s *service) authenticate(ctx context.Context, token Token) (Identity, error) {
	if token.IsZero() {
		return nil, ErrUnauthorized
	}
	id, err := s.d.Validator.Validate(ctx, token)
	if err != nil {
		return nil, err
	}
	if err := s.d.Access.Authorize(ctx, id.Subject()); err != nil {
		return nil, err
	}
	return id, nil
}

func (s *service) Active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *service) Shutdown() {
	s.stop()
	s.mu.Lock()
	s.closing = true
	all := make([]*callState, 0, len(s.calls))
	for _, c := range s.calls {
		all = append(all, c)
	}
	s.mu.Unlock()
	for _, c := range all {
		c.end(EndShutdown)
	}
}

func (s *service) Open(ctx context.Context, req OpenRequest) (Call, error) {
	if req.Identity == nil || req.Output == nil || req.Lang.IsZero() {
		return nil, errors.New("call: identity, language and output are required")
	}
	if !req.Resume.IsZero() {
		return s.resume(req)
	}
	subject := req.Identity.Subject()
	id, err := GenerateCallID()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return nil, ErrCallEnded
	}
	old := s.bySubject[subject]
	if old == nil && len(s.calls) >= s.set.MaxCalls {
		s.mu.Unlock()
		return nil, ErrBusy
	}
	s.mu.Unlock()
	if old != nil {
		old.end(EndReplaced)
	}

	who, err := NewCaller(req.Identity, s.d.Clock)
	if err != nil {
		return nil, err
	}
	c := &callState{svc: s, id: id, subject: subject, caller: who, out: &switchOutput{}, exp: req.Identity.ExpiresAt(),
		done: make(chan struct{}), kick: make(chan struct{}, 1)}
	now := s.d.Clock.Now()
	c.started, c.lastActivity = now, now
	c.out.swap(req.Output)
	sess, err := NewSession(SessionConfig{
		Call: id, Subject: subject, Caller: who, Lang: req.Lang, Voice: req.Voice,
		SystemPrompt: s.set.SystemPrompt, MaxHistory: s.set.MaxHistory, Chunker: s.set.Chunker,
		Lookahead: s.set.Lookahead, InputRate: s.set.InputRate, MaxUtterance: s.set.MaxUtterance,
		ToolPrompt: s.set.ToolPrompt, Location: s.set.Location, ToolTimeout: s.set.ToolTimeout, ConfirmTimeout: s.set.ConfirmTimeout, MaxToolRounds: s.set.MaxToolRounds,
	}, SessionDeps{
		Transcriber: s.d.Transcriber, Chat: s.d.Chat, Synthesizer: s.d.Synthesizer, Output: c.out,
		Clock: s.d.Clock, Observer: callObserver{c: c}, Metrics: s.d.Metrics,
		Tools: s.d.Tools, ToolChat: s.d.ToolChat,
	})
	if err != nil {
		return nil, err
	}
	c.sess = sess

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		sess.Close()
		return nil, ErrCallEnded
	}
	s.calls[id] = c
	s.bySubject[subject] = c
	s.mu.Unlock()
	c.mark(MarkCallStart, "new")
	s.d.Metrics.CallStarted()
	h := c.attach(0) // before the watcher starts: an unattached call is taken for a dropped one
	go c.watch()
	if s.d.Warmer != nil {
		go s.warm(c, req.Lang)
	}
	return h, nil
}

// warm prepares the backends for a new call, in the background.
func (s *service) warm(c *callState, lang Language) {
	ctx, cancel := context.WithTimeout(WithCaller(s.ctx, c.caller), 30*time.Second)
	defer cancel()
	start := s.d.Clock.Now()
	if err := s.d.Warmer.Warm(ctx, lang); err != nil {
		c.mark(MarkError, "warm-up: "+err.Error())
		return
	}
	c.mark(MarkWarmed, s.d.Clock.Now().Sub(start).Round(time.Millisecond).String())
}

func (s *service) resume(req OpenRequest) (Call, error) {
	s.mu.Lock()
	c := s.calls[req.Resume]
	s.mu.Unlock()
	if c == nil || c.subject != req.Identity.Subject() {
		return nil, ErrSessionNotFound
	}
	h, err := c.takeOver(req.Output, req.Identity)
	if err != nil {
		return nil, err
	}
	c.mark(MarkCallStart, "resumed")
	s.d.Metrics.CallResumed()
	return h, nil
}

func (s *service) forget(c *callState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.calls, c.id)
	if s.bySubject[c.subject] == c {
		delete(s.bySubject, c.subject)
	}
}

// callState is the call itself; a handle (attachment) is one connection's view of it.
type callState struct {
	svc     *service
	id      CallID
	subject Subject
	sess    Session
	caller  LiveCaller
	out     *switchOutput
	done    chan struct{}
	kick    chan struct{}

	mu           sync.Mutex
	started      time.Time
	exp          time.Time
	warned       bool
	gen          uint64
	attached     bool
	resumed      bool
	detachedAt   time.Time
	lastActivity time.Time
	asked        bool
	idleEndAt    time.Time
	ended        bool
	reason       EndReason
}

func (c *callState) mark(k MarkKind, detail string) {
	c.svc.d.Observer.Mark(Mark{Call: c.id, Subject: c.subject, Kind: k, At: c.svc.d.Clock.Now(), Detail: detail})
}

func (c *callState) wake() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// touch records that the person is active (resets the idle clock).
func (c *callState) touch() {
	c.mu.Lock()
	c.lastActivity = c.svc.d.Clock.Now()
	c.asked = false
	c.mu.Unlock()
	c.wake()
}

// attach makes a handle for the current connection. Callers must not hold c.mu.
func (c *callState) attach(resumed uint64) *attachment {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.attached = true
	c.detachedAt = time.Time{}
	return &attachment{c: c, gen: c.gen, resumed: resumed != 0}
}

func (c *callState) takeOver(out Output, id Identity) (*attachment, error) {
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return nil, ErrSessionNotFound
	}
	c.gen++ // the old connection's handle is stale from now on
	c.mu.Unlock()

	c.sess.Suspend() // cancels a running turn, using the old connection's estimate
	if old := c.out.swap(out); old != nil {
		old.Bye(EndReplaced)
	}
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return nil, ErrSessionNotFound
	}
	if err := c.caller.Renew(id); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	c.attached, c.detachedAt, c.resumed = true, time.Time{}, true
	c.exp, c.warned = id.ExpiresAt(), false
	gen := c.gen
	c.mu.Unlock()
	c.touch()
	c.sess.Resume()
	return &attachment{c: c, gen: gen, resumed: true}, nil
}

func (c *callState) current(gen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.ended && c.gen == gen
}

func (c *callState) detach(gen uint64) {
	c.mu.Lock()
	if c.ended || c.gen != gen {
		c.mu.Unlock()
		return
	}
	c.attached = false
	c.detachedAt = c.svc.d.Clock.Now()
	c.mu.Unlock()
	c.sess.Suspend()
	c.out.swap(nil)
	c.mark(MarkDetached, "")
	c.svc.d.Metrics.CallDetached()
	c.wake()
}

// end finishes the call once.
func (c *callState) end(reason EndReason) {
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	c.ended, c.reason = true, reason
	c.mu.Unlock()
	if reason != EndBye {
		if out := c.out.current(); out != nil {
			out.Bye(reason)
		}
	}
	c.sess.Close()
	c.svc.forget(c)
	c.mark(MarkCallEnd, reason.String())
	c.svc.d.Metrics.CallEnded(reason, c.svc.d.Clock.Now().Sub(c.started))
	close(c.done)
}

// watch enforces the limits: maximum duration, resume window, token expiry and idle time.
func (c *callState) watch() {
	clk := c.svc.d.Clock
	for {
		wait := c.nextWait()
		if wait <= 0 {
			c.fire() // something is due now
			if wait = c.nextWait(); wait <= 0 {
				wait = 100 * time.Millisecond // nothing resolved it: do not spin
			}
		}
		select {
		case <-c.done:
			return
		case <-c.kick:
		case <-clk.After(wait):
			c.fire()
		}
	}
}

// nextWait is the time until the next limit needs attention (zero or negative: now).
func (c *callState) nextWait() time.Duration {
	set := c.svc.set
	since, quiet := c.sess.IdleSince() // before c.mu: the session never calls back into the call under its lock
	now := c.svc.d.Clock.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.started.Add(set.MaxCall)
	consider := func(t time.Time) {
		if t.Before(next) {
			next = t
		}
	}
	if !c.attached {
		consider(c.detachedAt.Add(set.ResumeWindow))
	} else {
		if !c.warned {
			consider(c.exp.Add(-set.TokenWarn))
		}
		consider(c.exp.Add(set.TokenGrace))
		if set.IdleCheck > 0 {
			switch {
			case c.asked:
				consider(c.idleEndAt)
			case quiet:
				consider(laterOf(c.lastActivity, since).Add(set.IdleCheck))
			}
		}
	}
	return next.Sub(now)
}

// fire acts on every limit that has been reached.
func (c *callState) fire() {
	set := c.svc.set
	since, quiet := c.sess.IdleSince() // before c.mu: the session never calls back into the call under its lock
	now := c.svc.d.Clock.Now()
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	var end EndReason
	var warn time.Duration
	ask := false
	switch {
	case !now.Before(c.started.Add(set.MaxCall)):
		end = EndMaxDuration
	case !c.attached:
		if !now.Before(c.detachedAt.Add(set.ResumeWindow)) {
			end = EndResumeExpired
		}
	case !now.Before(c.exp.Add(set.TokenGrace)):
		end = EndTokenExpired
	default:
		if !c.warned && !now.Before(c.exp.Add(-set.TokenWarn)) {
			c.warned = true
			warn = c.exp.Sub(now)
		}
		if set.IdleCheck > 0 {
			switch {
			case c.asked && !now.Before(c.idleEndAt):
				end = EndIdle
			case !c.asked && quiet && !now.Before(laterOf(c.lastActivity, since).Add(set.IdleCheck)):
				c.asked = true
				c.idleEndAt = c.lastActivity.Add(set.IdleEnd)
				ask = true
			}
		}
	}
	c.mu.Unlock()
	switch {
	case end != 0:
		c.end(end)
	default:
		if warn > 0 {
			if out := c.out.current(); out != nil {
				out.TokenExpiring(warn)
			}
		}
		if ask {
			c.sess.Announce()
		}
	}
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// callObserver adds the call's own bookkeeping to the marks the session reports.
type callObserver struct{ c *callState }

func (o callObserver) Mark(m Mark) {
	switch {
	case m.Kind == MarkTurnDone:
		o.c.touch()
	case m.Kind == MarkState && strings.HasSuffix(m.Detail, ">listening"):
		o.c.wake() // the idle clock starts now
	}
	o.c.svc.d.Observer.Mark(m)
}

// attachment is the Call handle of one connection.
type attachment struct {
	c       *callState
	gen     uint64
	resumed bool
}

func (a *attachment) ID() CallID            { return a.c.id }
func (a *attachment) Subject() Subject      { return a.c.subject }
func (a *attachment) Resumed() bool         { return a.resumed }
func (a *attachment) LastTurn() TurnID      { return a.c.sess.LastTurn() }
func (a *attachment) Done() <-chan struct{} { return a.c.done }

func (a *attachment) Limits() Limits {
	return Limits{MaxCall: a.c.svc.set.MaxCall, ResumeWindow: a.c.svc.set.ResumeWindow}
}

func (a *attachment) EndReason() EndReason {
	a.c.mu.Lock()
	defer a.c.mu.Unlock()
	return a.c.reason
}

func (a *attachment) Audio(frame []byte) {
	if a.c.current(a.gen) {
		a.c.sess.Audio(frame)
	}
}

func (a *attachment) SpeechStarted() {
	if a.c.current(a.gen) {
		a.c.touch()
		a.c.sess.SpeechStarted()
	}
}

func (a *attachment) SpeechEnded(voiceEnd time.Time) {
	if a.c.current(a.gen) {
		a.c.sess.SpeechEnded(voiceEnd)
	}
}

func (a *attachment) SpeechCancelled() {
	if a.c.current(a.gen) {
		a.c.sess.SpeechCancelled()
	}
}

func (a *attachment) Interrupt(turn TurnID, played time.Duration) {
	if a.c.current(a.gen) {
		a.c.touch()
		a.c.sess.Interrupt(turn, played)
	}
}

func (a *attachment) Renew(ctx context.Context, token Token) error {
	if !a.c.current(a.gen) {
		return ErrCallEnded
	}
	err := a.renew(ctx, token)
	if !errors.Is(err, ErrCallEnded) {
		a.c.svc.d.Metrics.TokenRenewal(err == nil)
	}
	return err
}

func (a *attachment) renew(ctx context.Context, token Token) error {
	id, err := a.c.svc.d.Validator.Validate(ctx, token)
	if err != nil {
		return err
	}
	if id.Subject() != a.c.subject {
		return fmt.Errorf("%w: token is for another person", ErrUnauthorized)
	}
	if err := a.c.svc.d.Access.Authorize(ctx, id.Subject()); err != nil {
		return err
	}
	if err := a.c.caller.Renew(id); err != nil {
		return err
	}
	a.c.mu.Lock()
	a.c.exp, a.c.warned = id.ExpiresAt(), false
	a.c.mu.Unlock()
	a.c.wake()
	return nil
}

func (a *attachment) Detach() { a.c.detach(a.gen) }

func (a *attachment) Bye() {
	if a.c.current(a.gen) {
		a.c.end(EndBye)
	}
}

// switchOutput lets the call keep one Output while connections come and go. Without a connection it
// drops everything.
type switchOutput struct {
	mu  sync.RWMutex
	cur Output
}

func (o *switchOutput) swap(next Output) (old Output) {
	o.mu.Lock()
	defer o.mu.Unlock()
	old, o.cur = o.cur, next
	return old
}

func (o *switchOutput) current() Output {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.cur
}

func (o *switchOutput) State(s State) {
	if c := o.current(); c != nil {
		c.State(s)
	}
}

func (o *switchOutput) Transcript(t TurnID, text string) {
	if c := o.current(); c != nil {
		c.Transcript(t, text)
	}
}

func (o *switchOutput) ReplyText(t TurnID, n int, text string) {
	if c := o.current(); c != nil {
		c.ReplyText(t, n, text)
	}
}

func (o *switchOutput) Clip(ctx context.Context, cl Clip) error {
	c := o.current()
	if c == nil {
		return ErrCallEnded
	}
	return c.Clip(ctx, cl)
}

func (o *switchOutput) Played(t TurnID) time.Duration {
	if c := o.current(); c != nil {
		return c.Played(t)
	}
	return 0
}

func (o *switchOutput) TurnDone(t TurnID) {
	if c := o.current(); c != nil {
		c.TurnDone(t)
	}
}

func (o *switchOutput) ToolEvent(t TurnID, ev ToolEvent) {
	if c := o.current(); c != nil {
		c.ToolEvent(t, ev)
	}
}

func (o *switchOutput) TurnCancelled(t TurnID) {
	if c := o.current(); c != nil {
		c.TurnCancelled(t)
	}
}

func (o *switchOutput) TokenExpiring(in time.Duration) {
	if c := o.current(); c != nil {
		c.TokenExpiring(in)
	}
}

func (o *switchOutput) Failure(f Failure) {
	if c := o.current(); c != nil {
		c.Failure(f)
	}
}

func (o *switchOutput) Bye(r EndReason) {
	if c := o.current(); c != nil {
		c.Bye(r)
	}
}
