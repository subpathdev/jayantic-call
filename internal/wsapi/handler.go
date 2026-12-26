package wsapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// Options configure the handler: a plain settings struct (kept: no rule of its own).
type Options struct {
	Log *slog.Logger
	// Lead is how far ahead of playback audio is sent (default 400 ms).
	Lead time.Duration
	// OutRate is the sample rate of the speech, announced in the ready message.
	OutRate int
	// HelloTimeout is how long a new connection may take to say hello (default 10 s).
	HelloTimeout time.Duration
	// PingInterval is the WebSocket ping period (default 15 s).
	PingInterval time.Duration
	// MaxFramesPerSecond limits binary messages from one client (default 200: four times real time).
	MaxFramesPerSecond int
}

// Handler is the HTTP handler of the call service.
type Handler interface {
	http.Handler
	// Wait blocks until every connection handler has returned or ctx ends.
	Wait(ctx context.Context) error
}

// NewHandler returns the handler for GET /voice/v1/call (and /v1/call) only: health and metrics live on the admin port.
func NewHandler(svc call.Service, opt Options) (Handler, error) {
	if svc == nil {
		return nil, errors.New("wsapi: service is required")
	}
	if opt.Log == nil {
		opt.Log = slog.New(slog.DiscardHandler)
	}
	if opt.Lead <= 0 {
		opt.Lead = 400 * time.Millisecond
	}
	if opt.OutRate <= 0 {
		opt.OutRate = 22050
	}
	if opt.HelloTimeout <= 0 {
		opt.HelloTimeout = 10 * time.Second
	}
	if opt.PingInterval <= 0 {
		opt.PingInterval = 15 * time.Second
	}
	if opt.MaxFramesPerSecond <= 0 {
		opt.MaxFramesPerSecond = 200
	}
	h := &handler{svc: svc, opt: opt, mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /voice/v1/call", h.serveCall)
	h.mux.HandleFunc("GET /v1/call", h.serveCall)
	return h, nil
}

type handler struct {
	svc call.Service
	opt Options
	mux *http.ServeMux
	wg  sync.WaitGroup
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

func (h *handler) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// bearer returns the bearer token, or the zero Token if there is none or it is malformed; the
// service refuses the zero Token (and counts it as "no token").
func bearer(r *http.Request) call.Token {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return call.Token{}
	}
	t, err := call.ParseToken(strings.TrimSpace(raw))
	if err != nil {
		return call.Token{}
	}
	return t
}

func offers(r *http.Request, proto string) bool {
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(v, ",") {
			if strings.TrimSpace(p) == proto {
				return true
			}
		}
	}
	return false
}

func (h *handler) serveCall(w http.ResponseWriter, r *http.Request) {
	if !offers(r, Subprotocol) {
		http.Error(w, "missing WebSocket subprotocol "+Subprotocol, http.StatusBadRequest)
		return
	}
	id, err := h.svc.Authenticate(r.Context(), bearer(r))
	switch {
	case errors.Is(err, call.ErrUnauthorized):
		h.opt.Log.Info("upgrade refused", "reason", "unauthorized", "error", err.Error())
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	case errors.Is(err, call.ErrForbidden):
		h.opt.Log.Info("upgrade refused", "reason", "forbidden")
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	case err != nil:
		h.opt.Log.Error("authentication failed", "error", err.Error())
		http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:    []string{Subprotocol},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return // Accept has answered the client
	}
	conn.SetReadLimit(64 << 10)
	h.wg.Add(1)
	defer h.wg.Done()
	(&connection{h: h, conn: conn, id: id}).run(r.Context())
}

// connection is one WebSocket of a call.
type connection struct {
	h    *handler
	conn *websocket.Conn
	id   call.Identity
	out  *output
	call call.Call
	log  *slog.Logger
}

func (c *connection) run(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	c.log = c.h.opt.Log.With("sub", c.id.Subject().String())

	hello, err := c.readHello(ctx)
	if err != nil {
		c.log.Info("hello failed", "error", err.Error())
		if !errors.Is(err, context.DeadlineExceeded) {
			_ = c.conn.Close(CloseProtocol, "bad hello")
		}
		return
	}

	c.out = newOutput(c.h.opt.Lead)
	req := call.OpenRequest{Identity: c.id, Lang: hello.lang, Voice: hello.voice, Resume: hello.resume, Output: c.out}
	cl, err := c.h.svc.Open(ctx, req)
	if err != nil {
		code, text := CloseInternal, "internal"
		switch {
		case errors.Is(err, call.ErrSessionNotFound):
			code, text = CloseSessionUnknown, "session_not_found"
		case errors.Is(err, call.ErrCallEnded):
			code, text = CloseGoingAway, "shutting_down"
		case errors.Is(err, call.ErrBusy):
			code, text = CloseBusy, "busy"
		}
		c.log.Info("call refused", "reason", text)
		c.sendDirect(ctx, errorMsg{Type: "error", Code: text, Message: "cannot open the call", Fatal: true})
		_ = c.conn.Close(websocket.StatusCode(code), text)
		return
	}
	c.call = cl
	c.log = c.log.With("call", cl.ID().String())

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); c.write(ctx, cancel) }()
	go func() { defer wg.Done(); c.ping(ctx, cancel) }()

	lim := cl.Limits()
	c.out.sendFirst(readyMsg{
		Type: "ready", SessionID: cl.ID().String(), Resumed: cl.Resumed(), LastTurnID: cl.LastTurn().Seq(),
		AudioOut: audioOut{Codec: "pcm_s16le", Rate: c.h.opt.OutRate, FrameMS: int(audioFrame / time.Millisecond)},
		Limits:   limits{MaxCallS: int(lim.MaxCall.Seconds()), ResumeWindowS: int(lim.ResumeWindow.Seconds())},
		TokenInS: int(time.Until(c.id.ExpiresAt()).Seconds()),
	})
	c.out.release()

	// A call that the service ends (maximum duration, idle, shutdown, replaced) closes the socket
	// through the output's Bye, which unblocks the reader below.
	c.read(ctx, cancel)
	cancel()
	select {
	case <-cl.Done():
	default:
		cl.Detach()
	}
	wg.Wait()
}

type helloInfo struct {
	lang   call.Language
	voice  call.Voice
	resume call.CallID
}

func (c *connection) readHello(ctx context.Context) (helloInfo, error) {
	// A read that times out closes the connection without a close frame, so the timeout is a timer
	// that closes it properly instead.
	timedOut := make(chan struct{})
	timer := time.AfterFunc(c.h.opt.HelloTimeout, func() {
		close(timedOut)
		_ = c.conn.Close(CloseHelloTimeout, "no hello")
	})
	typ, data, err := c.conn.Read(ctx)
	if !timer.Stop() {
		<-timedOut
		return helloInfo{}, context.DeadlineExceeded
	}
	if err != nil {
		return helloInfo{}, err
	}
	if typ != websocket.MessageText {
		return helloInfo{}, errors.New("first message must be text")
	}
	kind, msg, err := decodeClient(data)
	if err != nil {
		return helloInfo{}, err
	}
	hm, ok := msg.(*helloMsg)
	if kind != "hello" || !ok {
		return helloInfo{}, fmt.Errorf("first message must be hello, got %q", kind)
	}
	if hm.V != ProtocolVersion {
		return helloInfo{}, fmt.Errorf("unsupported protocol version %d", hm.V)
	}
	if hm.AudioIn.Codec != "pcm_s16le" || hm.AudioIn.Rate != 16000 {
		return helloInfo{}, errors.New("audio_in must be pcm_s16le at 16000 Hz")
	}
	info := helloInfo{}
	lang := hm.Lang
	if lang == "" {
		lang = "de"
	}
	if info.lang, err = call.ParseLanguage(lang); err != nil {
		return helloInfo{}, err
	}
	if hm.Voice != "" {
		if info.voice, err = call.ParseVoice(hm.Voice); err != nil {
			return helloInfo{}, err
		}
	}
	if hm.SessionID != "" {
		if info.resume, err = call.ParseCallID(hm.SessionID); err != nil {
			return helloInfo{}, err
		}
	}
	return info, nil
}

// sendDirect writes one message before the writer goroutine exists.
func (c *connection) sendDirect(ctx context.Context, v any) {
	o := newOutput(0)
	o.release()
	o.send(v)
	m := <-o.msgs
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = c.conn.Write(wctx, m.typ, m.data)
}

// write is the only goroutine that writes to the socket.
func (c *connection) write(ctx context.Context, cancel context.CancelFunc) {
	for {
		select {
		case <-ctx.Done():
			_ = c.conn.CloseNow()
			return
		case <-c.out.dead:
			cancel()
			_ = c.conn.Close(websocket.StatusCode(CloseInternal), "client too slow")
			return
		case m := <-c.out.msgs:
			if m.closeCode != 0 {
				_ = c.conn.Close(m.closeCode, m.reason)
				cancel()
				return
			}
			wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.conn.Write(wctx, m.typ, m.data)
			wcancel()
			if err != nil {
				cancel()
				_ = c.conn.CloseNow()
				return
			}
		}
	}
}

// ping keeps NATs open and finds a dead peer; the reader answers the pongs.
func (c *connection) ping(ctx context.Context, cancel context.CancelFunc) {
	t := time.NewTicker(c.h.opt.PingInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.conn.Ping(pctx)
			pcancel()
			if err != nil {
				c.log.Info("peer did not answer ping")
				cancel()
				return
			}
		}
	}
}

func (c *connection) read(ctx context.Context, cancel context.CancelFunc) {
	limiter := newRate(c.h.opt.MaxFramesPerSecond)
	for {
		typ, data, err := c.conn.Read(ctx)
		if err != nil {
			if status := websocket.CloseStatus(err); status != -1 && status != websocket.StatusNormalClosure {
				c.log.Info("connection closed", "code", int(status))
			}
			return
		}
		if typ == websocket.MessageBinary {
			if !limiter.allow() {
				_ = c.conn.Close(CloseTooFast, "too many frames")
				return
			}
			c.audio(data)
			continue
		}
		if !c.control(ctx, data, cancel) {
			return
		}
	}
}

func (c *connection) audio(data []byte) {
	kind, _, _, payload, err := decodeFrame(data)
	if err != nil || kind != kindMic || len(payload) == 0 || len(payload) > 8192 || len(payload)%2 != 0 {
		c.out.send(errorMsg{Type: "error", Code: "bad_frame", Message: "ignored a malformed audio frame"})
		return
	}
	c.call.Audio(payload)
}

// control handles a JSON message and reports whether the connection goes on.
func (c *connection) control(ctx context.Context, data []byte, cancel context.CancelFunc) bool {
	kind, msg, err := decodeClient(data)
	if err != nil {
		c.out.send(errorMsg{Type: "error", Code: "protocol", Message: err.Error(), Fatal: true})
		c.out.closeWith(CloseProtocol, "protocol")
		return true // the writer closes after the error went out
	}
	switch kind {
	case "speech.start":
		c.call.SpeechStarted()
	case "speech.end":
		// The last voiced frame was hangover_ms before speech.end (0 if the client does not say).
		hang := min(max(msg.(*speechMsg).HangoverMS, 0), maxHangoverMS)
		c.call.SpeechEnded(time.Now().Add(-time.Duration(hang) * time.Millisecond))
	case "speech.cancel":
		c.call.SpeechCancelled()
	case "interrupt":
		m := msg.(*interruptMsg)
		turn, err := call.ParseTurnID(m.TurnID)
		if err != nil || m.PlayedMS < 0 {
			c.out.send(errorMsg{Type: "error", Code: "protocol", Message: "interrupt needs a turn_id and played_ms >= 0"})
			return true
		}
		c.call.Interrupt(turn, time.Duration(m.PlayedMS)*time.Millisecond)
	case "token":
		go c.renew(ctx, msg.(*tokenMsg).AccessToken)
	case "ping":
		c.out.send(simpleMsg{Type: "pong"})
	case "bye":
		c.call.Bye()
		_ = c.conn.Close(websocket.StatusNormalClosure, "bye")
		cancel()
		return false
	case "confirm":
		c.out.send(errorMsg{Type: "error", Code: call.FailUnsupported.String(), Message: "confirmations are not available: calls have no tools yet"})
	case "hello":
		c.out.send(errorMsg{Type: "error", Code: "protocol", Message: "hello was already sent"})
	default:
		c.out.send(errorMsg{Type: "error", Code: "unsupported", Message: "unknown message type"})
	}
	return true
}

// renew validates a new token and extends the call; a bad token ends it.
func (c *connection) renew(ctx context.Context, raw string) {
	token, err := call.ParseToken(raw)
	if err == nil {
		err = c.call.Renew(ctx, token)
	}
	switch {
	case err == nil:
		c.out.send(tokenOKMsg{Type: "token.ok"})
	case errors.Is(err, call.ErrCallEnded):
	default:
		c.log.Info("token renewal refused", "error", err.Error())
		c.out.send(errorMsg{Type: "error", Code: call.FailTokenInvalid.String(), Message: "the new token was refused", Fatal: false})
	}
}

// rate is a small token bucket for incoming audio frames.
type rate struct {
	mu     sync.Mutex
	perSec float64
	tokens float64
	last   time.Time
}

func newRate(perSec int) *rate {
	return &rate{perSec: float64(perSec), tokens: float64(perSec), last: time.Now()}
}

func (r *rate) allow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.tokens = min(r.perSec, r.tokens+now.Sub(r.last).Seconds()*r.perSec)
	r.last = now
	if r.tokens < 1 {
		return false
	}
	r.tokens--
	return true
}

// maxHangoverMS bounds the hangover a client reports in speech.end; a larger value counts as this.
const maxHangoverMS = 5000
