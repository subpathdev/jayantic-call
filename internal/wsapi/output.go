package wsapi

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/subpathdev/jayantic-call/internal/call"
)

const (
	// audioFrame is the length of one binary audio message to the client.
	audioFrame = 20 * time.Millisecond
	// playoutDelay is what the estimate of played audio assumes the client needs between receiving
	// a frame and playing it.
	playoutDelay = 100 * time.Millisecond
	queueSize    = 512
)

// outMsg is one message waiting for the writer goroutine; closeCode > 0 ends the connection.
type outMsg struct {
	typ       websocket.MessageType
	data      []byte
	closeCode websocket.StatusCode
	reason    string
}

// output implements call.Output for one connection. Control messages never block; audio is paced.
type output struct {
	lead time.Duration
	msgs chan outMsg
	dead chan struct{} // closed when the connection is unusable
	once sync.Once

	mu       sync.Mutex
	released bool
	pending  []outMsg
	plays    map[call.TurnID]*play
}

// play tracks the audio of one turn for the played estimate and the pacing.
type play struct {
	origin   time.Time     // when the first frame was sent
	playhead time.Time     // when everything sent so far has been played
	silent   time.Duration // time the client had nothing to play (the answer stalled)
	sent     time.Duration
}

func newOutput(lead time.Duration) *output {
	return &output{lead: lead, msgs: make(chan outMsg, queueSize), dead: make(chan struct{}), plays: map[call.TurnID]*play{}}
}

// kill marks the connection unusable; the reader and writer notice and stop.
func (o *output) kill() { o.once.Do(func() { close(o.dead) }) }

// release starts delivering messages: until the ready message is queued, the domain's first
// messages (the listening state) are held back so that ready comes first.
func (o *output) release() {
	o.mu.Lock()
	o.released = true
	pending := o.pending
	o.pending = nil
	o.mu.Unlock()
	for _, m := range pending {
		o.enqueue(m)
	}
}

// send queues a control message without blocking. A client that cannot keep up is cut off.
func (o *output) send(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	m := outMsg{typ: websocket.MessageText, data: data}
	o.mu.Lock()
	if !o.released {
		o.pending = append(o.pending, m)
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()
	o.enqueue(m)
}

// sendFirst queues a message ahead of everything the domain said before release (the ready message).
func (o *output) sendFirst(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	o.enqueue(outMsg{typ: websocket.MessageText, data: data})
}

func (o *output) enqueue(m outMsg) {
	select {
	case o.msgs <- m:
	default:
		o.kill()
	}
}

// closeWith queues the close after everything already queued.
func (o *output) closeWith(code websocket.StatusCode, reason string) {
	o.mu.Lock()
	released := o.released
	o.mu.Unlock()
	m := outMsg{closeCode: code, reason: reason}
	if !released {
		o.release()
	}
	o.enqueue(m)
}

func (o *output) State(s call.State) {
	o.send(stateMsg{Type: "state", State: s.String()})
}

func (o *output) ToolEvent(t call.TurnID, ev call.ToolEvent) {
	o.send(toolMsg{Type: "tool", TurnID: t.Seq(), Name: ev.Tool.String(), Phase: ev.Phase.String(), ExpiresS: int(ev.ExpiresIn.Seconds())})
}

func (o *output) Transcript(t call.TurnID, text string) {
	o.send(transcriptMsg{Type: "transcript.final", TurnID: t.Seq(), Text: text})
}

func (o *output) ReplyText(t call.TurnID, sentence int, text string) {
	o.send(replyTextMsg{Type: "reply.text", TurnID: t.Seq(), Sentence: sentence, Text: text})
}

// Clip sends audio.start, the frames paced to at most lead ahead of playback, and audio.end.
func (o *output) Clip(ctx context.Context, c call.Clip) error {
	pcm := c.Audio
	o.send(audioStartMsg{Type: "audio.start", TurnID: c.Turn.Seq(), Sentence: c.Sentence, Rate: pcm.Rate(),
		DurationMS: pcm.Duration().Milliseconds()})

	data := pcm.Bytes()
	size := pcm.Rate() * 2 * int(audioFrame/time.Millisecond) / 1000
	if size < 2 {
		size = 2
	}
	size &^= 1
	for off := 0; off < len(data); off += size {
		end := min(off+size, len(data))
		chunk := data[off:end]
		dur := time.Duration(len(chunk)/2) * time.Second / time.Duration(pcm.Rate())
		if err := o.pace(ctx, c.Turn, dur); err != nil {
			return err
		}
		msg := outMsg{typ: websocket.MessageBinary, data: encodeFrame(kindTTS, c.Turn.Seq(), uint16(c.Sentence), chunk)}
		select {
		case o.msgs <- msg:
		case <-ctx.Done():
			return ctx.Err()
		case <-o.dead:
			return context.Canceled
		}
	}
	o.send(audioEndMsg{Type: "audio.end", TurnID: c.Turn.Seq(), Sentence: c.Sentence})
	return nil
}

// pace waits until a frame of length dur may be sent and books it.
func (o *output) pace(ctx context.Context, turn call.TurnID, dur time.Duration) error {
	o.mu.Lock()
	now := time.Now()
	p := o.plays[turn]
	if p == nil {
		p = &play{origin: now, playhead: now}
		o.plays[turn] = p
	}
	if p.playhead.Before(now) { // nothing left to play: the answer stalled
		p.silent += now.Sub(p.playhead)
		p.playhead = now
	}
	wait := p.playhead.Add(-o.lead).Sub(now)
	p.playhead = p.playhead.Add(dur)
	p.sent += dur
	o.mu.Unlock()
	if wait <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-o.dead:
		return context.Canceled
	}
}

// Played estimates the audio of the turn that has been played: what was sent, but no more than the
// time since the first frame allows.
func (o *output) Played(t call.TurnID) time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	p := o.plays[t]
	if p == nil {
		return 0
	}
	elapsed := time.Since(p.origin) - p.silent - playoutDelay
	return max(0, min(p.sent, elapsed))
}

func (o *output) forget(t call.TurnID) {
	o.mu.Lock()
	delete(o.plays, t)
	o.mu.Unlock()
}

func (o *output) TurnDone(t call.TurnID) {
	o.send(turnMsg{Type: "turn.done", TurnID: t.Seq()})
	// Keep the estimate for a short while: a late interrupt corrects the history from the client's
	// own number, so the play state is only needed for the turn that is still running.
	o.forget(t)
}

func (o *output) TurnCancelled(t call.TurnID) {
	o.send(turnMsg{Type: "turn.cancelled", TurnID: t.Seq()})
	o.forget(t)
}

func (o *output) TokenExpiring(in time.Duration) {
	o.send(tokenExpiringMsg{Type: "token.expiring", InS: int(in.Seconds())})
}

func (o *output) Failure(f call.Failure) {
	o.send(errorMsg{Type: "error", Code: f.Kind.String(), Message: f.Message, Fatal: f.Fatal})
	if f.Fatal {
		o.closeWith(websocket.StatusCode(CloseInternal), "internal error")
	}
}

func (o *output) Bye(r call.EndReason) {
	o.send(byeMsg{Type: "bye", Reason: r.String()})
	o.closeWith(closeCodeFor(r), r.String())
}

func closeCodeFor(r call.EndReason) websocket.StatusCode {
	switch r {
	case call.EndMaxDuration:
		return CloseMaxDuration
	case call.EndIdle:
		return CloseIdle
	case call.EndTokenExpired:
		return CloseUnauthorized
	case call.EndReplaced:
		return CloseReplaced
	case call.EndShutdown:
		return CloseGoingAway
	}
	return CloseNormal
}
