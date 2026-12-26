package call_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
)

const twoSentences = "Das ist der erste Satz. Und hier kommt der zweite Satz."

type rig struct {
	sess  call.Session
	stt   *calltest.STT
	llm   *calltest.LLM
	tts   *calltest.TTS
	out   *calltest.Out
	marks *calltest.Marks
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{
		stt: &calltest.STT{Text: "Wie spät ist es"}, llm: &calltest.LLM{Answer: twoSentences},
		tts: &calltest.TTS{}, out: &calltest.Out{}, marks: &calltest.Marks{},
	}
	lang, _ := call.ParseLanguage("de")
	sub, _ := call.ParseSubject("jan")
	id, _ := call.GenerateCallID()
	sess, err := call.NewSession(call.SessionConfig{
		Call: id, Subject: sub, Lang: lang, SystemPrompt: "sys", MaxHistory: 16, InputRate: 16000,
		Chunker: call.ChunkerOptions{MinWords: 3},
	}, call.SessionDeps{Transcriber: r.stt, Chat: r.llm, Synthesizer: r.tts, Output: r.out, Clock: calltest.NewClock(), Observer: r.marks})
	if err != nil {
		t.Fatal(err)
	}
	r.sess = sess
	t.Cleanup(sess.Close)
	return r
}

// say feeds one second of audio as one utterance.
func (r *rig) say() {
	r.sess.SpeechStarted()
	for range 50 {
		r.sess.Audio(make([]byte, 640))
	}
	r.sess.SpeechEnded(time.Now())
}

func (r *rig) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s; events: %v", what, r.out.Events())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (r *rig) drain(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := r.sess.Drain(ctx); err != nil {
		t.Fatalf("drain: %v; events: %v", err, r.out.Events())
	}
}

func TestSessionRequiresDependencies(t *testing.T) {
	lang, _ := call.ParseLanguage("de")
	if _, err := call.NewSession(call.SessionConfig{Lang: lang, InputRate: 16000}, call.SessionDeps{}); err == nil {
		t.Error("session without dependencies accepted")
	}
	if _, err := call.NewSession(call.SessionConfig{InputRate: 16000}, call.SessionDeps{}); err == nil {
		t.Error("session without language accepted")
	}
}

func TestSessionAnswersAQuestion(t *testing.T) {
	r := newRig(t)
	r.say()
	r.drain(t)

	want := []string{
		"state listening", "state hearing", "state thinking",
		"transcript t1 Wie spät ist es",
		"reply t1/0 Das ist der erste Satz.", "state speaking", "clip t1/0",
		"reply t1/1 Und hier kommt der zweite Satz.", "clip t1/1",
		"done t1", "state listening",
	}
	got := r.out.Events()
	for _, ev := range want {
		if !slices.Contains(got, ev) {
			t.Errorf("missing event %q in %v", ev, got)
		}
	}
	hist := r.sess.History()
	wantHist := []call.Message{
		{Role: call.RoleUser, Text: "Wie spät ist es"},
		{Role: call.RoleAssistant, Text: "Das ist der erste Satz. Und hier kommt der zweite Satz."},
	}
	if !reflect.DeepEqual(hist, wantHist) {
		t.Errorf("history %v", hist)
	}
	if h := r.llm.Histories(); len(h) != 1 || h[0][0].Role != call.RoleSystem || h[0][0].Text != "sys" {
		t.Errorf("model got %v", h)
	}
	for _, k := range []call.MarkKind{call.MarkSpeechEnd, call.MarkTranscript, call.MarkFirstToken, call.MarkFirstSynth, call.MarkFirstAudio, call.MarkTurnDone} {
		if r.marks.Count(k) != 1 {
			t.Errorf("mark %d reported %d times", k, r.marks.Count(k))
		}
	}
}

func TestMarksNeverCarryText(t *testing.T) {
	r := newRig(t)
	r.say()
	r.drain(t)
	for _, m := range r.marks.All() {
		for _, secret := range []string{"Wie spät", "erste Satz", "zweite"} {
			if strings.Contains(m.Detail, secret) {
				t.Errorf("mark %d leaks %q in detail %q", m.Kind, secret, m.Detail)
			}
		}
	}
}

func TestSessionIgnoresShortAndEmptySpeech(t *testing.T) {
	t.Run("too short", func(t *testing.T) {
		r := newRig(t)
		r.sess.SpeechStarted()
		r.sess.Audio(make([]byte, 640*3)) // 60 ms
		r.sess.SpeechEnded(time.Now())
		if r.sess.State() != call.Listening || r.stt.Calls.Load() != 0 {
			t.Errorf("state %s, stt calls %d", r.sess.State(), r.stt.Calls.Load())
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		r := newRig(t)
		r.sess.SpeechStarted()
		r.sess.Audio(make([]byte, 640))
		r.sess.SpeechCancelled()
		if r.sess.State() != call.Listening {
			t.Errorf("state %s", r.sess.State())
		}
	})
	t.Run("audio outside speech is dropped", func(t *testing.T) {
		r := newRig(t)
		r.sess.Audio(make([]byte, 640*100))
		r.sess.SpeechStarted()
		r.sess.SpeechEnded(time.Now())
		if r.stt.Calls.Load() != 0 {
			t.Error("stale audio reached the transcriber")
		}
	})
	t.Run("no words", func(t *testing.T) {
		r := newRig(t)
		r.stt.Text = "  "
		r.say()
		r.drain(t)
		if r.llm.Histories() != nil || len(r.sess.History()) != 0 {
			t.Error("the model was asked for silence")
		}
		if r.sess.State() != call.Listening {
			t.Errorf("state %s", r.sess.State())
		}
	})
}

func TestSessionLongUtteranceEndsItself(t *testing.T) {
	r := newRig(t)
	r.sess.SpeechStarted()
	for range 2000 { // 40 s of 20 ms frames
		r.sess.Audio(make([]byte, 640))
	}
	r.waitFor(t, "forced end", func() bool { return r.stt.Calls.Load() == 1 })
	if got := r.stt.LastLen.Load(); got != 30*16000*2 {
		t.Errorf("utterance has %d bytes, want 30 s", got)
	}
}

func TestSessionStageFailures(t *testing.T) {
	tests := []struct {
		name string
		set  func(*rig)
		want string
	}{
		{"stt", func(r *rig) { r.stt.Err = errors.New("boom") }, "failure stt_failed"},
		{"chat", func(r *rig) { r.llm.Err = errors.New("boom") }, "failure model_failed"},
		{"tts", func(r *rig) { r.tts.Err = errors.New("boom") }, "failure tts_failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			tt.set(r)
			r.say()
			r.drain(t)
			if !r.out.Has(tt.want) {
				t.Errorf("want %q in %v", tt.want, r.out.Events())
			}
			if r.sess.State() != call.Listening {
				t.Errorf("state %s", r.sess.State())
			}
		})
	}
}

func TestBargeIn(t *testing.T) {
	// Every clip takes 300 ms real time to "send"; the first sentence is 500 ms of audio.
	tests := []struct {
		name string
		// interrupt starts the barge-in when the first clip is being sent.
		interrupt func(r *rig)
		played    time.Duration
		wantHist  []string // assistant text kept
	}{
		{"implicit, nothing heard", func(r *rig) { r.sess.SpeechStarted() }, 0, nil},
		{"implicit, first sentence heard", func(r *rig) { r.sess.SpeechStarted() }, 500 * time.Millisecond, []string{"Das ist der erste Satz."}},
		{"implicit, cut inside the first", func(r *rig) { r.sess.SpeechStarted() }, 400 * time.Millisecond, nil},
		{"interrupt message with played", func(r *rig) { r.sess.Interrupt(mustTurn(1), 500*time.Millisecond) }, 0, []string{"Das ist der erste Satz."}},
		{"interrupt message, nothing played", func(r *rig) { r.sess.Interrupt(mustTurn(1), 0) }, 400 * time.Millisecond, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			r.out.ClipHold = 300 * time.Millisecond
			r.out.PlayedFn = func(call.TurnID) time.Duration { return tt.played }
			r.say()
			r.waitFor(t, "first clip", func() bool { return r.out.Has("clip t1/0") })
			tt.interrupt(r)

			if !r.out.Has("cancelled t1") {
				t.Errorf("no cancel in %v", r.out.Events())
			}
			if r.out.Has("done t1") {
				t.Error("an interrupted answer was reported as done")
			}
			var kept string
			if h := r.sess.History(); len(h) > 0 && h[len(h)-1].Role == call.RoleAssistant {
				kept = h[len(h)-1].Text
			}
			if want := strings.Join(tt.wantHist, " "); kept != want {
				t.Errorf("history kept %q, want %q", kept, want)
			}
			wantState := call.Hearing
			if strings.HasPrefix(tt.name, "interrupt message") {
				wantState = call.Listening
			}
			if r.sess.State() != wantState {
				t.Errorf("state %s, want %s", r.sess.State(), wantState)
			}
			if r.llm.Closed.Load() != 1 {
				t.Errorf("model stream closed %d times, want 1", r.llm.Closed.Load())
			}
		})
	}
}

func mustTurn(n uint32) call.TurnID {
	id, err := call.ParseTurnID(n)
	if err != nil {
		panic(err)
	}
	return id
}

func TestBargeInDuringTranscriptionAndThinking(t *testing.T) {
	t.Run("stt running", func(t *testing.T) {
		r := newRig(t)
		r.stt.Delay = 5 * time.Second
		r.say()
		r.waitFor(t, "thinking", func() bool { return r.sess.State() == call.Thinking })
		start := time.Now()
		r.sess.SpeechStarted()
		if time.Since(start) > time.Second {
			t.Error("barge-in did not cancel the transcription promptly")
		}
		if r.sess.State() != call.Hearing || len(r.sess.History()) != 0 {
			t.Errorf("state %s, history %v", r.sess.State(), r.sess.History())
		}
	})
	t.Run("model slow", func(t *testing.T) {
		r := newRig(t)
		r.llm.Delay = 5 * time.Second
		r.say()
		r.waitFor(t, "model asked", func() bool { return len(r.llm.Histories()) == 1 })
		r.sess.SpeechStarted()
		if r.sess.State() != call.Hearing {
			t.Errorf("state %s", r.sess.State())
		}
		// the user message stays, there is no assistant message
		if h := r.sess.History(); len(h) != 1 || h[0].Role != call.RoleUser {
			t.Errorf("history %v", h)
		}
	})
}

func TestNextTurnSeesTruncatedHistory(t *testing.T) {
	r := newRig(t)
	r.out.ClipHold = 300 * time.Millisecond
	r.out.PlayedFn = func(call.TurnID) time.Duration { return 500 * time.Millisecond }
	r.say()
	r.waitFor(t, "first clip", func() bool { return r.out.Has("clip t1/0") })
	r.sess.Interrupt(mustTurn(1), 500*time.Millisecond)
	r.out.ClipHold = 0
	r.stt.Text = "Und morgen?"
	r.say()
	r.drain(t)

	hs := r.llm.Histories()
	if len(hs) != 2 {
		t.Fatalf("model asked %d times", len(hs))
	}
	got := hs[1]
	want := []call.Message{
		{Role: call.RoleSystem, Text: "sys"},
		{Role: call.RoleUser, Text: "Wie spät ist es"},
		{Role: call.RoleAssistant, Text: "Das ist der erste Satz."},
		{Role: call.RoleUser, Text: "Und morgen?"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("second prompt:\n got %v\nwant %v", got, want)
	}
}

func TestInterruptOfOldOrUnknownTurnIsIgnored(t *testing.T) {
	r := newRig(t)
	r.out.ClipHold = 200 * time.Millisecond
	r.say()
	r.waitFor(t, "first clip", func() bool { return r.out.Has("clip t1/0") })
	r.sess.Interrupt(mustTurn(9), 0)
	r.drain(t)
	if !r.out.Has("done t1") {
		t.Errorf("the answer was cut by an interrupt of another turn: %v", r.out.Events())
	}
}

func TestLateInterruptCorrectsHistory(t *testing.T) {
	r := newRig(t)
	r.say()
	r.drain(t) // the whole answer was sent
	if h := r.sess.History(); len(h) != 2 || !strings.Contains(h[1].Text, "zweite") {
		t.Fatalf("history %v", h)
	}
	// the client says it only played the first sentence (500 ms) before the user spoke
	r.sess.Interrupt(mustTurn(1), 500*time.Millisecond)
	h := r.sess.History()
	if len(h) != 2 || h[1].Text != "Das ist der erste Satz." {
		t.Errorf("history after late interrupt: %v", h)
	}
	// and a second one does nothing
	r.sess.Interrupt(mustTurn(1), 0)
	if h2 := r.sess.History(); len(h2) != 2 {
		t.Errorf("history %v", h2)
	}
}

func TestSuspendAndResume(t *testing.T) {
	r := newRig(t)
	r.out.ClipHold = 300 * time.Millisecond
	r.out.PlayedFn = func(call.TurnID) time.Duration { return 500 * time.Millisecond }
	r.say()
	r.waitFor(t, "first clip", func() bool { return r.out.Has("clip t1/0") })
	r.sess.Suspend()
	if r.sess.State() != call.Reconnecting {
		t.Fatalf("state %s", r.sess.State())
	}
	if h := r.sess.History(); len(h) != 2 || h[1].Text != "Das ist der erste Satz." {
		t.Errorf("history after suspend: %v", h)
	}
	r.sess.Resume()
	if r.sess.State() != call.Listening {
		t.Errorf("state %s", r.sess.State())
	}
	r.sess.Suspend()
	r.sess.Suspend() // twice is fine
	r.sess.Close()
	if r.sess.State() != call.Idle {
		t.Errorf("state %s after close", r.sess.State())
	}
}

func TestAnnounce(t *testing.T) {
	r := newRig(t)
	r.sess.Announce()
	r.drain(t)
	got := r.out.Events()
	for _, ev := range []string{"reply t1/0 Bist du noch da?", "clip t1/0", "done t1"} {
		if !slices.Contains(got, ev) {
			t.Errorf("missing %q in %v", ev, got)
		}
	}
	if len(r.sess.History()) != 0 || r.stt.Calls.Load() != 0 || len(r.llm.Histories()) != 0 {
		t.Error("the question went through STT, model or history")
	}
	if r.sess.State() != call.Listening {
		t.Errorf("state %s", r.sess.State())
	}

	// not while busy
	r.sess.SpeechStarted()
	r.sess.Announce()
	if r.sess.State() != call.Hearing {
		t.Errorf("state %s", r.sess.State())
	}
}

func TestIdleSince(t *testing.T) {
	r := newRig(t)
	if _, ok := r.sess.IdleSince(); !ok {
		t.Error("a new session is quiet")
	}
	r.sess.SpeechStarted()
	if _, ok := r.sess.IdleSince(); ok {
		t.Error("a hearing session is not quiet")
	}
}

func TestSynthesisIsBoundedByTheLookahead(t *testing.T) {
	r := newRig(t)
	r.llm.Answer = strings.Repeat("Das ist ein ganzer Satz mit Worten. ", 12)
	r.out.ClipHold = 400 * time.Millisecond // the output is the slow stage
	r.say()
	r.waitFor(t, "first clip", func() bool { return r.out.Has("clip t1/0") })
	time.Sleep(150 * time.Millisecond)
	// one being sent, two queued, one waiting for a slot: never the whole answer
	if n := r.tts.Calls.Load(); n > 4 {
		t.Errorf("%d sentences synthesised while the first is still being sent, want at most 4", n)
	}
	r.sess.SpeechStarted() // cancel the rest
}
