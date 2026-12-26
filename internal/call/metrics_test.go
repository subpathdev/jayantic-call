package call_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
)

func tokenOf(s string) call.Token { t, _ := call.ParseToken(s); return t }

func speak(c call.Call, r *svcRig) {
	c.SpeechStarted()
	for range 50 {
		c.Audio(make([]byte, 640))
	}
	c.SpeechEnded(r.clk.Now().Add(-300 * time.Millisecond)) // the last voiced frame was 300 ms ago
}

func TestMetricsOfATurnAndACall(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(time.Hour))
	c, out := r.open(t, "t", "")
	speak(c, r)
	eventually(t, "answer", func() bool { return out.Has("done t1") })
	c.Bye()
	eventually(t, "call end", done(c))

	r.met.Get(func(m *calltest.Metrics) {
		if m.Started != 1 || m.Turns != 1 || m.Ended[call.EndBye] != 1 || len(m.Durations) != 1 {
			t.Errorf("started %d turns %d ended %v durations %v", m.Started, m.Turns, m.Ended, m.Durations)
		}
		for _, s := range call.Stages() {
			if n := len(m.Stages[s]); n != 1 {
				t.Errorf("stage %s observed %d times, want once", s, n)
			}
		}
		if h := m.Stages[call.StageHangover]; len(h) == 1 && h[0] != 300*time.Millisecond {
			t.Errorf("hangover %v, want 300ms", h[0])
		}
		for _, s := range call.Stages() {
			if s != call.StageHangover && m.Stages[s][0] < 300*time.Millisecond {
				t.Errorf("stage %s = %v: it must include the hangover", s, m.Stages[s][0])
			}
		}
		if m.BargeIns != 0 || len(m.BackendErrors) != 0 {
			t.Errorf("barge-ins %d, backend errors %v", m.BargeIns, m.BackendErrors)
		}
	})
}

func TestMetricsOfABargeIn(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(time.Hour))
	c, out := r.open(t, "t", "")
	out.ClipHold = 300 * time.Millisecond
	speak(c, r)
	eventually(t, "first clip", func() bool { return out.Has("clip t1/0") })
	c.SpeechStarted() // the person talks over the answer
	r.met.Get(func(m *calltest.Metrics) {
		if m.BargeIns != 1 || len(m.Stops) != 1 {
			t.Errorf("barge-ins %d, stops %v", m.BargeIns, m.Stops)
		}
	})
}

func TestMetricsOfResumeAndDrop(t *testing.T) {
	r := newSvc(t, call.Settings{}, nil)
	r.val.Add("t", "jan", r.clk.Now().Add(time.Hour))
	c, _ := r.open(t, "t", "")
	id := c.ID().String()
	c.Detach()
	c2, _ := r.open(t, "t", id)
	_ = c2
	r.met.Get(func(m *calltest.Metrics) {
		if m.Started != 1 || m.Detached != 1 || m.Resumed != 1 {
			t.Errorf("started %d detached %d resumed %d", m.Started, m.Detached, m.Resumed)
		}
	})
}

type failing struct{ err error }

func (f failing) Validate(context.Context, call.Token) (call.Identity, error) { return nil, f.err }

func TestMetricsOfRejectedUpgrades(t *testing.T) {
	tests := []struct {
		name  string
		token call.Token
		err   error
		deny  bool
		want  call.RejectReason
	}{
		{"no token", call.Token{}, nil, false, call.RejectNoToken},
		{"expired", tokenOf("x"), fmt.Errorf("%w: %w", call.ErrUnauthorized, call.ErrTokenExpired), false, call.RejectExpired},
		{"wrong audience", tokenOf("x"), fmt.Errorf("%w: %w", call.ErrUnauthorized, call.ErrWrongAudience), false, call.RejectWrongAudience},
		{"bad signature", tokenOf("x"), fmt.Errorf("%w: bad signature", call.ErrUnauthorized), false, call.RejectInvalid},
		{"validator down", tokenOf("x"), errors.New("jwks unreachable"), false, call.RejectUnavailable},
		{"not allowed", tokenOf("ok"), nil, true, call.RejectNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			met := calltest.NewMetrics()
			val := calltest.NewValidator()
			val.Add("ok", "mallory", time.Now().Add(time.Hour))
			var validator call.TokenValidator = val
			if tt.err != nil {
				validator = failing{tt.err}
			}
			deny := calltest.Deny{"mallory": tt.deny}
			svc, err := call.NewService(call.Settings{}, call.Deps{
				Transcriber: &calltest.STT{}, Chat: &calltest.LLM{}, Synthesizer: &calltest.TTS{},
				Validator: validator, Access: deny, Clock: calltest.NewClock(), Observer: &calltest.Marks{}, Metrics: met,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(svc.Shutdown)
			if _, err := svc.Authenticate(context.Background(), tt.token); err == nil {
				t.Fatal("upgrade accepted")
			}
			met.Get(func(m *calltest.Metrics) {
				if len(m.Rejected) != 1 || m.Rejected[tt.want] != 1 {
					t.Errorf("rejected %v, want %s once", m.Rejected, tt.want)
				}
			})
		})
	}
}

func TestMetricsOfTokenRenewal(t *testing.T) {
	r := newSvc(t, call.Settings{IdleCheck: -1}, nil)
	r.val.Add("old", "jan", r.clk.Now().Add(10*time.Minute))
	r.val.Add("new", "jan", r.clk.Now().Add(20*time.Minute))
	c, _ := r.open(t, "old", "")
	if err := c.Renew(context.Background(), tokenOf("bogus")); err == nil {
		t.Fatal("bogus token renewed")
	}
	if err := c.Renew(context.Background(), tokenOf("new")); err != nil {
		t.Fatal(err)
	}
	r.met.Get(func(m *calltest.Metrics) {
		if m.Renewals[true] != 1 || m.Renewals[false] != 1 {
			t.Errorf("renewals %v", m.Renewals)
		}
	})
}

type statusErr struct{}

func (statusErr) Error() string   { return "502 bad gateway" }
func (statusErr) StatusCode() int { return 502 }

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

var _ net.Error = timeoutErr{}

func TestMetricsOfBackendErrors(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(r *svcRig, llm *calltest.LLM, tts *calltest.TTS)
		backend string
		kind    string
	}{
		{"stt status", func(r *svcRig, _ *calltest.LLM, _ *calltest.TTS) { r.stt.Err = statusErr{} }, "stt", "status"},
		{"stt timeout", func(r *svcRig, _ *calltest.LLM, _ *calltest.TTS) { r.stt.Err = timeoutErr{} }, "stt", "timeout"},
		{"stt deadline", func(r *svcRig, _ *calltest.LLM, _ *calltest.TTS) { r.stt.Err = context.DeadlineExceeded }, "stt", "timeout"},
		{"stt other", func(r *svcRig, _ *calltest.LLM, _ *calltest.TTS) { r.stt.Err = errors.New("connection refused") }, "stt", "other"},
		{"llm", func(_ *svcRig, l *calltest.LLM, _ *calltest.TTS) { l.Err = statusErr{} }, "llm", "status"},
		{"tts", func(_ *svcRig, _ *calltest.LLM, t *calltest.TTS) { t.Err = timeoutErr{} }, "tts", "timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			met := calltest.NewMetrics()
			val := calltest.NewValidator()
			clk := calltest.NewClock()
			val.Add("t", "jan", clk.Now().Add(time.Hour))
			rig := &svcRig{clk: clk, val: val, stt: &calltest.STT{Text: "Hallo"}, met: met}
			llm, tts := &calltest.LLM{Answer: twoSentences}, &calltest.TTS{}
			tt.setup(rig, llm, tts)
			svc, err := call.NewService(call.Settings{IdleCheck: -1}, call.Deps{
				Transcriber: rig.stt, Chat: llm, Synthesizer: tts, Validator: val, Access: calltest.Deny{},
				Clock: clk, Observer: &calltest.Marks{}, Metrics: met,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(svc.Shutdown)
			rig.svc = svc
			c, _ := rig.open(t, "t", "")
			speak(c, rig)
			eventually(t, "the backend error", func() bool {
				n := 0
				met.Get(func(m *calltest.Metrics) { n = m.BackendErrors[[2]string{tt.backend, tt.kind}] })
				return n > 0
			})
		})
	}
}
