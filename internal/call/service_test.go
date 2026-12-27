package call_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
)

type svcRig struct {
	warmer *countingWarmer
	svc    call.Service
	clk    *calltest.Clock
	val    *calltest.Validator
	stt    *calltest.STT
	marks  *calltest.Marks
	met    *calltest.Metrics
}

func newSvc(t *testing.T, set call.Settings, deny calltest.Deny) *svcRig {
	t.Helper()
	return newSvcWith(t, set, deny, nil)
}

func newSvcWith(t *testing.T, set call.Settings, deny calltest.Deny, w *countingWarmer) *svcRig {
	t.Helper()
	r := &svcRig{clk: calltest.NewClock(), val: calltest.NewValidator(), stt: &calltest.STT{Text: "Hallo"}, marks: &calltest.Marks{}, met: calltest.NewMetrics()}
	set.Chunker = call.ChunkerOptions{MinWords: 3}
	var warmer call.Warmer
	if w != nil {
		warmer, r.warmer = w, w
	}
	svc, err := call.NewService(set, call.Deps{
		Warmer:      warmer,
		Transcriber: r.stt, Chat: &calltest.LLM{Answer: twoSentences}, Synthesizer: &calltest.TTS{},
		Validator: r.val, Access: deny, Clock: r.clk, Observer: r.marks, Metrics: r.met,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Shutdown)
	r.svc = svc
	return r
}

func (r *svcRig) open(t *testing.T, token string, resume string) (call.Call, *calltest.Out) {
	t.Helper()
	c, out, err := r.tryOpen(token, resume)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return c, out
}

func (r *svcRig) tryOpen(token, resume string) (call.Call, *calltest.Out, error) {
	tok, _ := call.ParseToken(token)
	id, err := r.svc.Authenticate(context.Background(), tok)
	if err != nil {
		return nil, nil, err
	}
	lang, _ := call.ParseLanguage("de")
	req := call.OpenRequest{Identity: id, Lang: lang}
	if resume != "" {
		rid, err := call.ParseCallID(resume)
		if err != nil {
			return nil, nil, err
		}
		req.Resume = rid
	}
	out := &calltest.Out{}
	req.Output = out
	c, err := r.svc.Open(context.Background(), req)
	return c, out, err
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func done(c call.Call) func() bool {
	return func() bool {
		select {
		case <-c.Done():
			return true
		default:
			return false
		}
	}
}

func TestAuthenticate(t *testing.T) {
	r := newSvc(t, call.Settings{}, calltest.Deny{"mallory": true})
	r.val.Add("good", "jan", r.clk.Now().Add(time.Hour))
	r.val.Add("evil", "mallory", r.clk.Now().Add(time.Hour))
	tests := []struct {
		token string
		want  error
	}{{"good", nil}, {"unknown", call.ErrUnauthorized}, {"evil", call.ErrForbidden}}
	for _, tt := range tests {
		tok, _ := call.ParseToken(tt.token)
		_, err := r.svc.Authenticate(context.Background(), tok)
		if !errors.Is(err, tt.want) || (tt.want == nil && err != nil) {
			t.Errorf("Authenticate(%q) = %v, want %v", tt.token, err, tt.want)
		}
	}
	if _, err := r.svc.Authenticate(context.Background(), call.Token{}); !errors.Is(err, call.ErrUnauthorized) {
		t.Errorf("zero token: %v", err)
	}
}

func TestNewServiceRequiresDependencies(t *testing.T) {
	if _, err := call.NewService(call.Settings{}, call.Deps{}); err == nil {
		t.Error("service without dependencies accepted")
	}
}

func TestOpenAndResume(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("jan-token", "jan", r.clk.Now().Add(time.Hour))
	r.val.Add("anna-token", "anna", r.clk.Now().Add(time.Hour))

	c, out := r.open(t, "jan-token", "")
	if c.Resumed() || c.Subject().String() != "jan" || c.Limits().MaxCall != 30*time.Minute || c.Limits().ResumeWindow != time.Minute {
		t.Errorf("fresh call: resumed %v, subject %s, limits %+v", c.Resumed(), c.Subject(), c.Limits())
	}
	if !out.Has("state listening") {
		t.Errorf("events %v", out.Events())
	}
	id := c.ID().String()

	// the connection drops; the call is parked
	c.Detach()
	if r.svc.Active() != 1 {
		t.Fatalf("active %d", r.svc.Active())
	}
	if !out.Has("state reconnecting") {
		t.Errorf("events %v", out.Events())
	}

	// somebody else cannot resume it, and neither can a made-up ID
	if _, _, err := r.tryOpen("anna-token", id); !errors.Is(err, call.ErrSessionNotFound) {
		t.Errorf("other person resumed: %v", err)
	}
	if _, _, err := r.tryOpen("jan-token", strings.Repeat("0", 32)); !errors.Is(err, call.ErrSessionNotFound) {
		t.Errorf("unknown id: %v", err)
	}

	c2, out2 := r.open(t, "jan-token", id)
	if !c2.Resumed() || c2.ID() != c.ID() {
		t.Errorf("resumed %v, same id %v", c2.Resumed(), c2.ID() == c.ID())
	}
	if !out2.Has("state listening") {
		t.Errorf("events %v", out2.Events())
	}
	// the old handle is stale
	c.SpeechStarted()
	if out2.Has("state hearing") {
		t.Error("a stale handle drove the call")
	}
	c2.SpeechStarted()
	eventually(t, "hearing", func() bool { return out2.Has("state hearing") })
}

func TestResumeTakesOverAnAttachedConnection(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(time.Hour))
	c, oldOut := r.open(t, "t", "")
	c2, newOut := r.open(t, "t", c.ID().String())
	if !oldOut.Has("bye replaced") {
		t.Errorf("old connection was not told: %v", oldOut.Events())
	}
	c.Detach() // the stale connection's cleanup must not park the call
	c2.SpeechStarted()
	eventually(t, "hearing", func() bool { return newOut.Has("state hearing") })
	if r.svc.Active() != 1 {
		t.Errorf("active %d", r.svc.Active())
	}
}

func TestNewCallReplacesTheOldOneOfTheSamePerson(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(time.Hour))
	first, firstOut := r.open(t, "t", "")
	second, _ := r.open(t, "t", "")
	eventually(t, "first call over", done(first))
	if first.EndReason() != call.EndReplaced || !firstOut.Has("bye replaced") {
		t.Errorf("reason %s, events %v", first.EndReason(), firstOut.Events())
	}
	if r.svc.Active() != 1 || done(second)() {
		t.Error("the new call should be the only one")
	}
}

func TestTooManyCalls(t *testing.T) {
	r := newSvc(t, call.Settings{MaxCalls: 1}, nil)
	r.val.Add("a", "jan", r.clk.Now().Add(time.Hour))
	r.val.Add("b", "anna", r.clk.Now().Add(time.Hour))
	r.open(t, "a", "")
	if _, _, err := r.tryOpen("b", ""); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Errorf("second call: %v", err)
	}
}

func TestMaxDuration(t *testing.T) {
	r := newSvc(t, call.Settings{MaxCall: 10 * time.Minute, IdleCheck: -1}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(24*time.Hour))
	c, out := r.open(t, "t", "")
	r.clk.Advance(9 * time.Minute)
	if done(c)() {
		t.Fatal("ended too early")
	}
	r.clk.Advance(2 * time.Minute)
	eventually(t, "max duration", done(c))
	if c.EndReason() != call.EndMaxDuration || !out.Has("bye max_duration") {
		t.Errorf("reason %s, events %v", c.EndReason(), out.Events())
	}
	if r.svc.Active() != 0 {
		t.Errorf("active %d", r.svc.Active())
	}
	if _, _, err := r.tryOpen("t", c.ID().String()); !errors.Is(err, call.ErrSessionNotFound) {
		t.Errorf("resume of an ended call: %v", err)
	}
}

func TestResumeWindowExpires(t *testing.T) {
	r := newSvc(t, call.Settings{IdleCheck: -1}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(24*time.Hour))
	c, _ := r.open(t, "t", "")
	c.Detach()
	r.clk.Advance(59 * time.Second)
	if done(c)() {
		t.Fatal("dropped before the window ended")
	}
	// The watcher may register its timer after an Advance; keep the clock moving until it fires.
	eventually(t, "window", func() bool { r.clk.Advance(time.Second); return done(c)() })
	if c.EndReason() != call.EndResumeExpired || r.svc.Active() != 0 {
		t.Errorf("reason %s, active %d", c.EndReason(), r.svc.Active())
	}
}

func TestTokenRenewal(t *testing.T) {
	r := newSvc(t, call.Settings{IdleCheck: -1}, nil)
	start := r.clk.Now()
	r.val.Add("old", "jan", start.Add(10*time.Minute))
	r.val.Add("new", "jan", start.Add(20*time.Minute))
	r.val.Add("other", "anna", start.Add(20*time.Minute))
	c, out := r.open(t, "old", "")

	r.clk.Advance(9*time.Minute + 30*time.Second) // 30 s before expiry; the warning is due at 60 s
	eventually(t, "warning", func() bool {
		for _, e := range out.Events() {
			if strings.HasPrefix(e, "token-expiring") {
				return true
			}
		}
		return false
	})

	tok := func(s string) call.Token { x, _ := call.ParseToken(s); return x }
	if err := c.Renew(context.Background(), tok("other")); !errors.Is(err, call.ErrUnauthorized) {
		t.Errorf("token of another person: %v", err)
	}
	if err := c.Renew(context.Background(), tok("bogus")); !errors.Is(err, call.ErrUnauthorized) {
		t.Errorf("bogus token: %v", err)
	}
	if err := c.Renew(context.Background(), tok("new")); err != nil {
		t.Fatalf("renew: %v", err)
	}
	r.clk.Advance(2 * time.Minute) // past the old expiry plus grace
	if done(c)() {
		t.Fatal("the call ended although the token was renewed")
	}
}

func TestTokenExpiresWithoutRenewal(t *testing.T) {
	r := newSvc(t, call.Settings{IdleCheck: -1}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(10*time.Minute))
	c, out := r.open(t, "t", "")
	r.clk.Advance(10*time.Minute + 10*time.Second)
	if done(c)() {
		t.Fatal("the grace period was ignored")
	}
	r.clk.Advance(10 * time.Second)
	eventually(t, "token end", done(c))
	if c.EndReason() != call.EndTokenExpired || !out.Has("bye token_expired") {
		t.Errorf("reason %s, events %v", c.EndReason(), out.Events())
	}
}

func TestIdleCheckAndEnd(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(24*time.Hour))
	c, out := r.open(t, "t", "")
	r.clk.Advance(59 * time.Second)
	if out.Has("reply t1/0 Bist du noch da?") {
		t.Fatal("asked too early")
	}
	r.clk.Advance(2 * time.Second)
	eventually(t, "question", func() bool { return out.Has("done t1") })
	if !out.Has("reply t1/0 Bist du noch da?") {
		t.Errorf("events %v", out.Events())
	}
	r.clk.Advance(30 * time.Second)
	if done(c)() {
		t.Fatal("ended before two minutes of silence")
	}
	r.clk.Advance(40 * time.Second) // 2 min 11 s
	eventually(t, "idle end", done(c))
	if c.EndReason() != call.EndIdle || !out.Has("bye idle") {
		t.Errorf("reason %s, events %v", c.EndReason(), out.Events())
	}
}

func TestSpeechResetsTheIdleClock(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(24*time.Hour))
	c, out := r.open(t, "t", "")
	r.clk.Advance(50 * time.Second)
	c.SpeechStarted()
	c.SpeechCancelled() // back to listening, but the person was active
	r.clk.Advance(30 * time.Second)
	time.Sleep(20 * time.Millisecond)
	if out.Has("clip t1/0") || done(c)() {
		t.Errorf("idle handling ignored the speech: %v", out.Events())
	}
}

func TestByeEndsTheCall(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(time.Hour))
	c, out := r.open(t, "t", "")
	c.Bye()
	eventually(t, "end", done(c))
	if c.EndReason() != call.EndBye || out.Has("bye bye") {
		t.Errorf("reason %s, events %v", c.EndReason(), out.Events())
	}
}

func TestShutdownEndsEveryCall(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("a", "jan", r.clk.Now().Add(time.Hour))
	r.val.Add("b", "anna", r.clk.Now().Add(time.Hour))
	c1, o1 := r.open(t, "a", "")
	c2, _ := r.open(t, "b", "")
	r.svc.Shutdown()
	eventually(t, "end", func() bool { return done(c1)() && done(c2)() })
	if !o1.Has("bye shutdown") {
		t.Errorf("events %v", o1.Events())
	}
	if _, _, err := r.tryOpen("a", ""); !errors.Is(err, call.ErrCallEnded) {
		t.Errorf("open after shutdown: %v", err)
	}
}

func TestEndToEndTurnThroughTheService(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(time.Hour))
	c, out := r.open(t, "t", "")
	c.SpeechStarted()
	for range 50 {
		c.Audio(make([]byte, 640))
	}
	c.SpeechEnded(time.Now())
	eventually(t, "answer", func() bool { return out.Has("done t1") })
	if who := r.stt.LastCaller.Load(); who != "jan" {
		t.Errorf("speech-to-text ran for %v, not for the caller", who)
	}
	if c.LastTurn().Seq() != 1 {
		t.Errorf("last turn %v", c.LastTurn())
	}
	c.Interrupt(mustTurn(1), 500*time.Millisecond) // late interrupt reaches the session
}

type countingWarmer struct {
	n   atomic.Int32
	who atomic.Value
}

func (w *countingWarmer) Warm(ctx context.Context, _ call.Language) error {
	if c, ok := call.CallerFrom(ctx); ok {
		w.who.Store(c.Subject().String())
	}
	w.n.Add(1)
	return nil
}

func TestNewCallWarmsTheBackendsOnce(t *testing.T) {
	r := newSvcWith(t, call.Settings{}, nil, &countingWarmer{})
	w := r.warmer
	r.val.Add("t", "jan", r.clk.Now().Add(time.Hour))
	c, _ := r.open(t, "t", "")
	eventually(t, "warm-up", func() bool { return w.n.Load() == 1 && r.marks.Count(call.MarkWarmed) == 1 })
	c.Detach()
	r.open(t, "t", c.ID().String()) // a resume does not warm again
	time.Sleep(30 * time.Millisecond)
	if w.n.Load() != 1 {
		t.Errorf("warm-up ran %d times", w.n.Load())
	}
	if who := w.who.Load(); who != "jan" {
		t.Errorf("warm-up ran for %v, not for the caller", who)
	}
}
