// Package callclient is a small client of the call protocol (docs/protocol.md) for tests and
// measurements: it finds speech with an energy endpointer, streams it, plays the answer, barges in
// and reconnects, and records the timings of every turn. It is not a product client.
package callclient

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/vad"
)

const subprotocol = "jayantic.call.v1"

// Options configure a client: a plain settings struct (kept: no rule of its own).
type Options struct {
	URL   string
	Token call.Token
	Lang  string
	Voice string

	Speaker Speaker
	Log     io.Writer // live timeline lines; nil for none

	Hangover, Onset, BargeOnset time.Duration
	// DropAfterAudio, if positive, closes the socket that long after the first audio frame of the
	// first answer (a network drop, for the reconnect test); the client then resumes.
	DropAfterAudio time.Duration
	// ReconnectGiveUp is how long to keep trying to resume (default 60 s).
	ReconnectGiveUp time.Duration
	// ShowText prints transcripts and reply sentences in the live lines.
	ShowText bool
}

// Client talks the protocol.
type Client interface {
	// Run feeds the source to the call until it ends or ctx is cancelled, then says bye. It returns
	// how the call ended.
	Run(ctx context.Context, src Source) (Result, error)
	// WaitIdle blocks until the assistant has answered everything sent so far and stopped playing.
	WaitIdle(ctx context.Context) error
}

// Result is what happened in a call.
type Result struct {
	Turns      []Turn
	Barges     []Barge
	Reconnects []Reconnect
	// CloseCode is the WebSocket close code that ended the call (0 if the client ended it).
	CloseCode int
	// EndReason is the reason of the last bye message from the service.
	EndReason string
	Duration  time.Duration
}

// Turn holds the times of one question and its answer; zero times did not happen.
type Turn struct {
	ID         uint32
	VoiceEnd   time.Time // last voiced frame
	SpeechEnd  time.Time // speech.end sent
	Transcript time.Time
	FirstAudio time.Time
	Done       time.Time
	Cancelled  time.Time
	TextLen    int
}

// Barge holds the times of one barge-in.
type Barge struct {
	Turn      uint32
	Onset     time.Time // the voice began
	Detected  time.Time // the endpointer decided (after the debounce)
	Stopped   time.Time // playback flushed
	Sent      time.Time // interrupt sent
	Cancelled time.Time // turn.cancelled received
	PlayedMS  int64
}

// Reconnect holds the times of one drop and resume.
type Reconnect struct {
	Dropped time.Time
	Ready   time.Time
	Resumed bool
}

// New returns a Client.
func New(opt Options) (Client, error) {
	if opt.URL == "" || opt.Token.IsZero() || opt.Speaker == nil {
		return nil, errors.New("callclient: URL, token and speaker are required")
	}
	if opt.Lang == "" {
		opt.Lang = "de"
	}
	if opt.ReconnectGiveUp <= 0 {
		opt.ReconnectGiveUp = 60 * time.Second
	}
	return &client{opt: opt, idle: make(chan struct{}, 1)}, nil
}

type client struct {
	opt Options

	mu        sync.Mutex
	conn      *websocket.Conn
	start     time.Time
	session   string
	lastTurn  uint32
	state     string
	busy      bool // an utterance was sent and the assistant has not gone back to listening
	turns     []*Turn
	pending   []*Turn // utterances sent, waiting for their transcript
	byID      map[uint32]*Turn
	barges    []*Barge
	curBarge  *Barge
	recon     []Reconnect
	rates     map[[2]uint32]int
	closeCode int
	endReason string
	dropAt    time.Time
	dropped   bool
	idle      chan struct{}
}

func (c *client) logf(format string, a ...any) {
	if c.opt.Log == nil {
		return
	}
	c.mu.Lock()
	start := c.start
	c.mu.Unlock()
	fmt.Fprintf(c.opt.Log, "%8.3fs %s\n", time.Since(start).Seconds(), fmt.Sprintf(format, a...))
}

func (c *client) WaitIdle(ctx context.Context) error {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		c.mu.Lock()
		quiet := !c.busy && (c.state == "listening" || c.state == "confirming")
		c.mu.Unlock()
		if quiet && !c.opt.Speaker.Playing() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (c *client) dial(ctx context.Context) (*websocket.Conn, error) {
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+c.opt.Token.Reveal())
	conn, _, err := websocket.Dial( //nolint:bodyclose // the library closes the upgrade response body
		ctx, c.opt.URL, &websocket.DialOptions{
			Subprotocols: []string{subprotocol}, HTTPHeader: hdr, CompressionMode: websocket.CompressionDisabled,
		})
	if err != nil {
		return nil, redactToken(err, c.opt.Token)
	}
	conn.SetReadLimit(1 << 20)
	return conn, nil
}

func redactToken(err error, t call.Token) error {
	if t.Reveal() != "" && contains(err.Error(), t.Reveal()) {
		return errors.New("connection failed (details hidden: they contained the token)")
	}
	return err
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

type helloOut struct {
	Type      string `json:"type"`
	V         int    `json:"v"`
	Client    any    `json:"client"`
	Lang      string `json:"lang"`
	Voice     string `json:"voice,omitempty"`
	AudioIn   any    `json:"audio_in"`
	SessionID string `json:"session_id,omitempty"`
	LastTurn  uint32 `json:"last_turn_id,omitempty"`
}

type ctrl struct {
	Type        string `json:"type"`
	TMS         int64  `json:"t_ms,omitempty"`
	HangoverMS  int64  `json:"hangover_ms,omitempty"`
	TurnID      uint32 `json:"turn_id,omitempty"`
	PlayedMS    *int64 `json:"played_ms,omitempty"`
	AccessToken string `json:"access_token,omitempty"`
}

// connect dials, says hello (resuming the session if there is one) and waits for ready.
func (c *client) connect(ctx context.Context) (resumed bool, err error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	session, last := c.session, c.lastTurn
	c.mu.Unlock()
	h := helloOut{Type: "hello", V: 1, Client: map[string]string{"platform": "linux-test", "version": "0"}, Lang: c.opt.Lang,
		Voice: c.opt.Voice, AudioIn: map[string]any{"codec": "pcm_s16le", "rate": MicRate, "frame_ms": 20}, SessionID: session, LastTurn: last}
	b, _ := json.Marshal(h)
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		conn.CloseNow()
		return false, err
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		typ, data, err := conn.Read(rctx)
		if err != nil {
			conn.CloseNow()
			return false, err
		}
		if typ != websocket.MessageText {
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["type"] == "ready" {
			c.mu.Lock()
			c.conn = conn
			c.session, _ = m["session_id"].(string)
			resumed, _ = m["resumed"].(bool)
			c.mu.Unlock()
			lim, _ := m["limits"].(map[string]any)
			c.logf("ready: session %.8s… resumed=%v max_call=%vs", c.session, resumed, lim["max_call_s"])
			return resumed, nil
		}
		if m["type"] == "error" {
			c.logf("error before ready: %v", m["code"])
		}
	}
}

func (c *client) send(ctx context.Context, m ctrl) error {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return errors.New("not connected")
	}
	b, _ := json.Marshal(m)
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, b)
}

func (c *client) sendFrame(ctx context.Context, pcm []byte) error {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return errors.New("not connected")
	}
	b := make([]byte, 7+len(pcm))
	b[0] = 1
	copy(b[7:], pcm)
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return conn.Write(wctx, websocket.MessageBinary, b)
}

func (c *client) Run(ctx context.Context, src Source) (Result, error) {
	c.mu.Lock()
	c.start = time.Now()
	c.byID = map[uint32]*Turn{}
	c.rates = map[[2]uint32]int{}
	c.mu.Unlock()
	if _, err := c.connect(ctx); err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		c.readLoop(ctx, cancel)
	}()
	err := c.micLoop(ctx, src)
	if err == nil {
		// the input is over: let the last answer finish before hanging up
		wctx, wcancel := context.WithTimeout(ctx, 60*time.Second)
		_ = c.WaitIdle(wctx)
		wcancel()
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		cancel()
	}
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn != nil && ctx.Err() == nil {
		_ = c.send(ctx, ctrl{Type: "bye"})
		_ = conn.Close(websocket.StatusNormalClosure, "bye")
	}
	cancel()
	<-readDone
	_ = c.opt.Speaker.Close()
	return c.result(), nil
}

func (c *client) result() Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := Result{CloseCode: c.closeCode, EndReason: c.endReason, Duration: time.Since(c.start), Reconnects: c.recon}
	for _, t := range c.turns {
		r.Turns = append(r.Turns, *t)
	}
	for _, b := range c.barges {
		r.Barges = append(r.Barges, *b)
	}
	return r
}

// micLoop runs the endpointer over the source and streams utterances.
func (c *client) micLoop(ctx context.Context, src Source) error {
	cfg := vad.Default()
	cfg.Hangover, cfg.Onset = c.opt.Hangover, c.opt.Onset
	if cfg.Hangover <= 0 {
		cfg.Hangover = 500 * time.Millisecond
	}
	if cfg.Onset <= 0 {
		cfg.Onset = 100 * time.Millisecond
	}
	barge := c.opt.BargeOnset
	if barge <= 0 {
		barge = 250 * time.Millisecond
	}
	ep := vad.New(cfg)
	var ring [][]byte // the last 400 ms, the pre-roll of an utterance
	inSpeech := false

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case fr, ok := <-src.Frames():
			if !ok {
				return nil
			}
			c.mu.Lock()
			busy := c.busy || c.opt.Speaker.Playing()
			c.mu.Unlock()
			if busy {
				ep.SetOnset(barge)
			} else {
				ep.SetOnset(cfg.Onset)
			}
			ev := ep.Feed(fr.Data, fr.At)
			switch ev.Kind {
			case vad.Start:
				inSpeech = true
				c.speechStart(ctx, ev.Onset, busy)
				for _, f := range ring {
					_ = c.sendFrame(ctx, f)
				}
				ring = nil
			case vad.End:
				_ = c.sendFrame(ctx, fr.Data)
				inSpeech = false
				c.speechEnd(ctx, ev.VoiceEnd)
			case vad.Dropped:
				_ = c.sendFrame(ctx, fr.Data)
				inSpeech = false
				_ = c.send(ctx, ctrl{Type: "speech.cancel"})
				c.logf("speech too short, cancelled")
			default:
				if inSpeech {
					_ = c.sendFrame(ctx, fr.Data)
				} else {
					ring = append(ring, fr.Data)
					if len(ring) > 20 {
						ring = ring[1:]
					}
				}
			}
		}
	}
}

func (c *client) speechStart(ctx context.Context, onset time.Time, busy bool) {
	detected := time.Now()
	c.mu.Lock()
	turn := c.lastTurn
	c.mu.Unlock()
	if busy {
		b := &Barge{Turn: turn, Onset: onset, Detected: detected}
		played := c.opt.Speaker.Stop(turn)
		b.Stopped = time.Now()
		b.PlayedMS = played.Milliseconds()
		c.mu.Lock()
		hasTurn := c.lastTurn != 0
		c.barges = append(c.barges, b)
		c.curBarge = b
		c.mu.Unlock()
		c.logf("barge-in: voice onset %.0f ms ago, playback stopped (turn %d, played %d ms)", detected.Sub(onset).Seconds()*1000, turn, b.PlayedMS)
		if hasTurn {
			pm := b.PlayedMS
			b.Sent = time.Now()
			_ = c.send(ctx, ctrl{Type: "interrupt", TurnID: turn, PlayedMS: &pm})
		}
	} else {
		c.logf("speech start")
	}
	_ = c.send(ctx, ctrl{Type: "speech.start"})
}

func (c *client) speechEnd(ctx context.Context, voiceEnd time.Time) {
	t := &Turn{VoiceEnd: voiceEnd, SpeechEnd: time.Now()}
	c.mu.Lock()
	c.turns = append(c.turns, t)
	c.pending = append(c.pending, t)
	c.busy = true
	c.mu.Unlock()
	_ = c.send(ctx, ctrl{Type: "speech.end", HangoverMS: time.Since(voiceEnd).Milliseconds()})
	c.logf("speech end sent (%.0f ms after the last voiced frame)", t.SpeechEnd.Sub(voiceEnd).Seconds()*1000)
}

// readLoop handles the service's messages and reconnects after a drop.
func (c *client) readLoop(ctx context.Context, cancel context.CancelFunc) {
	for {
		c.mu.Lock()
		conn := c.conn
		c.mu.Unlock()
		err := c.readConn(ctx, conn)
		if ctx.Err() != nil {
			return
		}
		code := websocket.CloseStatus(err)
		c.mu.Lock()
		c.conn = nil
		c.busy = false
		c.mu.Unlock()
		c.opt.Speaker.Stop(0)
		switch code {
		case websocket.StatusNormalClosure, 1001, 4401, 4403, 4404, 4408, 4409, 4410, 4411, 4400, 4503, 4429:
			c.mu.Lock()
			c.closeCode = int(code)
			c.mu.Unlock()
			c.logf("call ended by the service: close code %d", code)
			cancel()
			return
		}
		dropped := time.Now()
		c.logf("connection lost (%v); trying to resume", err)
		if !c.reconnect(ctx, dropped) {
			cancel()
			return
		}
	}
}

func (c *client) reconnect(ctx context.Context, dropped time.Time) bool {
	backoff := 500 * time.Millisecond
	deadline := dropped.Add(c.opt.ReconnectGiveUp)
	for time.Now().Before(deadline) {
		resumed, err := c.connect(ctx)
		if err == nil {
			c.mu.Lock()
			c.recon = append(c.recon, Reconnect{Dropped: dropped, Ready: time.Now(), Resumed: resumed})
			c.mu.Unlock()
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		c.logf("reconnect failed: %v", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 4*time.Second)
	}
	c.logf("gave up resuming")
	return false
}

func (c *client) readConn(ctx context.Context, conn *websocket.Conn) error {
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		now := time.Now()
		if typ == websocket.MessageBinary {
			c.onAudio(ctx, conn, data, now)
			continue
		}
		var m struct {
			Type     string `json:"type"`
			State    string `json:"state"`
			TurnID   uint32 `json:"turn_id"`
			Sentence uint32 `json:"sentence"`
			Rate     int    `json:"rate"`
			Text     string `json:"text"`
			Code     string `json:"code"`
			Message  string `json:"message"`
			Reason   string `json:"reason"`
			InS      int    `json:"in_s"`
			Name     string `json:"name"`
			Phase    string `json:"phase"`
			ExpiresS int    `json:"expires_s"`
		}
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if m.Type == "tool" {
			c.logf("tool %s: %s (turn %d)", m.Name, m.Phase, m.TurnID)
			continue
		}
		c.onControl(ctx, m.Type, m.State, m.TurnID, m.Sentence, m.Rate, m.Text, m.Code, m.Message, m.Reason, m.InS, now)
	}
}

func (c *client) onAudio(ctx context.Context, _ *websocket.Conn, data []byte, now time.Time) {
	if len(data) < 7 {
		return
	}
	turn := binary.BigEndian.Uint32(data[1:])
	sentence := uint32(binary.BigEndian.Uint16(data[5:]))
	c.mu.Lock()
	rate := c.rates[[2]uint32{turn, sentence}]
	t := c.byID[turn]
	first := t != nil && t.FirstAudio.IsZero()
	if first {
		t.FirstAudio = now
	}
	if turn > c.lastTurn {
		c.lastTurn = turn
	}
	drop := c.opt.DropAfterAudio > 0 && !c.dropped && c.dropAt.IsZero()
	if drop {
		c.dropAt = now.Add(c.opt.DropAfterAudio)
	}
	conn := c.conn
	c.mu.Unlock()
	if first {
		c.logf("first audio of turn %d", turn)
	}
	if rate > 0 {
		_ = c.opt.Speaker.Write(turn, rate, data[7:])
	}
	c.mu.Lock()
	shouldDrop := !c.dropped && !c.dropAt.IsZero() && now.After(c.dropAt)
	if shouldDrop {
		c.dropped = true
	}
	c.mu.Unlock()
	if shouldDrop && conn != nil {
		c.logf("chaos: dropping the connection now")
		_ = conn.CloseNow()
	}
	_ = ctx
}

func (c *client) onControl(ctx context.Context, typ, state string, turn, sentence uint32, rate int, text, code, message, reason string, inS int, now time.Time) {
	switch typ {
	case "state":
		c.mu.Lock()
		c.state = state
		if state == "listening" || state == "confirming" { // confirming: the assistant waits for a yes or no
			c.busy = false
		}
		c.mu.Unlock()
		c.logf("state %s", state)
	case "transcript.final":
		c.mu.Lock()
		if len(c.pending) > 0 {
			t := c.pending[0]
			c.pending = c.pending[1:]
			t.ID, t.Transcript, t.TextLen = turn, now, len([]rune(text))
			c.byID[turn] = t
		}
		if turn > c.lastTurn {
			c.lastTurn = turn
		}
		c.mu.Unlock()
		if c.opt.ShowText {
			c.logf("transcript t%d: %s", turn, text)
		} else {
			c.logf("transcript t%d (%d chars)", turn, len([]rune(text)))
		}
	case "reply.text":
		if c.opt.ShowText {
			c.logf("reply t%d/%d: %s", turn, sentence, text)
		}
	case "audio.start":
		c.mu.Lock()
		c.rates[[2]uint32{turn, sentence}] = rate
		c.mu.Unlock()
	case "turn.done":
		c.mu.Lock()
		if t := c.byID[turn]; t != nil {
			t.Done = now
		}
		c.mu.Unlock()
		c.logf("turn %d: all audio sent", turn)
	case "turn.cancelled":
		c.mu.Lock()
		if t := c.byID[turn]; t != nil {
			t.Cancelled = now
		}
		if b := c.curBarge; b != nil && b.Cancelled.IsZero() {
			b.Cancelled = now
		}
		c.mu.Unlock()
		c.logf("turn %d cancelled", turn)
	case "token.expiring":
		c.logf("token expires in %d s: sending it again", inS)
		_ = c.send(ctx, ctrl{Type: "token", AccessToken: c.opt.Token.Reveal()})
	case "error":
		c.logf("error from the service: %s (%s)", code, message)
	case "bye":
		c.mu.Lock()
		c.endReason = reason
		c.mu.Unlock()
		c.logf("bye: %s", reason)
	}
}
