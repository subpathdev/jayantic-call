package wsapi

import (
	"context"
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
)

func clip(t *testing.T, turn uint32, sentence int, ms int) call.Clip {
	t.Helper()
	id, _ := call.ParseTurnID(turn)
	pcm, err := call.NewPCM(22050, make([]byte, 22050*2*ms/1000))
	if err != nil {
		t.Fatal(err)
	}
	return call.Clip{Turn: id, Sentence: sentence, Audio: pcm}
}

func drain(o *output) (control, audio int) {
	for {
		select {
		case m := <-o.msgs:
			if m.typ == 2 { // websocket.MessageBinary
				audio++
			} else {
				control++
			}
		default:
			return
		}
	}
}

func TestClipIsPacedAheadOfPlayback(t *testing.T) {
	o := newOutput(200 * time.Millisecond)
	o.release()
	start := time.Now()
	if err := o.Clip(context.Background(), clip(t, 1, 0, 1000)); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	// a second of audio, sent at most 200 ms ahead: the last frame goes out about 800 ms in
	if took < 700*time.Millisecond || took > 950*time.Millisecond {
		t.Errorf("sending a 1 s clip with a 200 ms lead took %v, want about 800 ms", took)
	}
	control, audio := drain(o)
	if audio != 50 || control != 2 { // audio.start and audio.end
		t.Errorf("%d audio frames and %d control messages, want 50 and 2", audio, control)
	}
}

func TestSecondClipFollowsWithoutGap(t *testing.T) {
	o := newOutput(100 * time.Millisecond)
	o.release()
	start := time.Now()
	for i := range 2 {
		if err := o.Clip(context.Background(), clip(t, 1, i, 500)); err != nil {
			t.Fatal(err)
		}
	}
	took := time.Since(start)
	if took < 800*time.Millisecond || took > 1000*time.Millisecond {
		t.Errorf("two 500 ms clips took %v, want about 900 ms", took)
	}
}

func TestClipStopsWhenCancelled(t *testing.T) {
	o := newOutput(50 * time.Millisecond)
	o.release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := o.Clip(ctx, clip(t, 1, 0, 5000))
	if err == nil || time.Since(start) > 400*time.Millisecond {
		t.Errorf("err %v after %v", err, time.Since(start))
	}
}

func TestPlayedEstimate(t *testing.T) {
	o := newOutput(50 * time.Millisecond)
	o.release()
	id, _ := call.ParseTurnID(1)
	if o.Played(id) != 0 {
		t.Error("a turn without audio has played nothing")
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(450 * time.Millisecond); cancel() }()
	_ = o.Clip(ctx, clip(t, 1, 0, 5000))
	p := o.Played(id)
	// about 450 ms since the first frame, less the 100 ms playout delay
	if p < 250*time.Millisecond || p > 450*time.Millisecond {
		t.Errorf("played estimate %v, want about 350 ms", p)
	}
	o.TurnCancelled(id)
	if o.Played(id) != 0 {
		t.Error("the estimate must be forgotten with the turn")
	}
}

func TestControlMessagesWaitForRelease(t *testing.T) {
	o := newOutput(0)
	o.State(call.Listening)
	o.sendFirst(readyMsg{Type: "ready"})
	if len(o.msgs) != 1 {
		t.Fatalf("before release only ready is queued, got %d", len(o.msgs))
	}
	o.release()
	if len(o.msgs) != 2 {
		t.Fatalf("after release %d messages", len(o.msgs))
	}
	first := <-o.msgs
	if string(first.data) != `{"type":"ready","session_id":"","resumed":false,"last_turn_id":0,"audio_out":{"codec":"","rate":0,"frame_ms":0},"limits":{"max_call_s":0,"resume_window_s":0},"token_expires_in_s":0}` {
		t.Errorf("first message %s", first.data)
	}
}

func TestSlowClientIsCutOff(t *testing.T) {
	o := newOutput(0)
	o.release()
	for range queueSize + 10 {
		o.State(call.Listening)
	}
	select {
	case <-o.dead:
	default:
		t.Error("a full queue must kill the connection")
	}
}
