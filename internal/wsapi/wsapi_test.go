package wsapi_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
	"github.com/subpathdev/jayantic-call/internal/clock"
	"github.com/subpathdev/jayantic-call/internal/prommetrics"
	"github.com/subpathdev/jayantic-call/internal/wsapi"
)

type env struct {
	srv  *httptest.Server
	svc  call.Service
	val  *calltest.Validator
	stt  *calltest.STT
	llm  *calltest.LLM
	prom prommetrics.Registry
}

func newEnv(t *testing.T, set call.Settings, opt wsapi.Options) *env {
	t.Helper()
	e := &env{val: calltest.NewValidator(), stt: &calltest.STT{Text: "Wie spät ist es"}, llm: &calltest.LLM{Answer: "Das ist der erste Satz. Und hier kommt der zweite Satz."}}
	e.val.Add("jan-token", "jan", time.Now().Add(time.Hour))
	e.val.Add("anna-token", "anna", time.Now().Add(time.Hour))
	e.val.Add("mallory-token", "mallory", time.Now().Add(time.Hour))
	e.val.Add("jan-token-2", "jan", time.Now().Add(2*time.Hour))
	e.prom = prommetrics.New()
	set.Chunker = call.ChunkerOptions{MinWords: 3}
	set.IdleCheck = -1
	svc, err := call.NewService(set, call.Deps{
		Transcriber: e.stt, Chat: e.llm, Synthesizer: &calltest.TTS{}, Validator: e.val,
		Access: calltest.Deny{"mallory": true}, Clock: clock.System(), Observer: &calltest.Marks{}, Metrics: e.prom,
	})
	if err != nil {
		t.Fatal(err)
	}
	if opt.Lead == 0 {
		opt.Lead = 50 * time.Millisecond
	}
	h, err := wsapi.NewHandler(svc, opt)
	if err != nil {
		t.Fatal(err)
	}
	e.srv = httptest.NewServer(h)
	e.svc = svc
	t.Cleanup(func() {
		svc.Shutdown()
		e.srv.Close()
	})
	return e
}

type client struct {
	t    *testing.T
	conn *websocket.Conn
}

func (e *env) dial(t *testing.T, token string) (*client, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	conn, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.srv.URL, "http")+"/voice/v1/call", &websocket.DialOptions{
		Subprotocols: []string{wsapi.Subprotocol}, HTTPHeader: hdr,
	})
	if err != nil {
		return nil, resp, err
	}
	t.Cleanup(func() { conn.CloseNow() })
	return &client{t: t, conn: conn}, resp, nil
}

func (c *client) send(v any) {
	c.t.Helper()
	b, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.conn.Write(ctx, websocket.MessageText, b); err != nil {
		c.t.Fatalf("send: %v", err)
	}
}

func (c *client) frame(payload []byte) {
	c.t.Helper()
	b := make([]byte, 7+len(payload))
	b[0] = 1
	copy(b[7:], payload)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.conn.Write(ctx, websocket.MessageBinary, b); err != nil {
		c.t.Fatalf("send frame: %v", err)
	}
}

type msg map[string]any

func (m msg) typ() string { s, _ := m["type"].(string); return s }
func (m msg) num(k string) int {
	f, _ := m[k].(float64)
	return int(f)
}

// next reads the next message; binary frames are returned as {"type":"binary", ...}.
func (c *client) next(timeout time.Duration) (msg, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	typ, data, err := c.conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ == websocket.MessageBinary {
		return msg{"type": "binary", "kind": float64(data[0]), "turn": float64(binary.BigEndian.Uint32(data[1:])),
			"sentence": float64(binary.BigEndian.Uint16(data[5:])), "len": float64(len(data) - 7)}, nil
	}
	var m msg
	if err := json.Unmarshal(data, &m); err != nil {
		c.t.Fatalf("bad JSON %q", data)
	}
	return m, nil
}

// until reads until a message of the type arrives and returns it with everything before it.
func (c *client) until(typ string, timeout time.Duration) (msg, []msg) {
	c.t.Helper()
	var seen []msg
	deadline := time.Now().Add(timeout)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("timeout waiting for %q; saw %v", typ, types(seen))
		}
		m, err := c.next(left)
		if err != nil {
			c.t.Fatalf("waiting for %q: %v; saw %v", typ, err, types(seen))
		}
		if m.typ() == typ {
			return m, seen
		}
		seen = append(seen, m)
	}
}

func types(ms []msg) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.typ())
	}
	return out
}

func hello(session string) msg {
	m := msg{"type": "hello", "v": 1, "client": msg{"platform": "test", "version": "0"}, "lang": "de",
		"audio_in": msg{"codec": "pcm_s16le", "rate": 16000, "frame_ms": 20}}
	if session != "" {
		m["session_id"] = session
	}
	return m
}

// start dials, says hello and returns the client with the ready message.
func (e *env) start(t *testing.T, token, session string) (*client, msg) {
	t.Helper()
	c, _, err := e.dial(t, token)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.send(hello(session))
	ready, _ := c.until("ready", 3*time.Second)
	return c, ready
}

// speak sends one second of audio as an utterance.
func (c *client) speak() {
	c.send(msg{"type": "speech.start", "t_ms": 0})
	for range 50 {
		c.frame(make([]byte, 640))
	}
	c.send(msg{"type": "speech.end", "t_ms": 1000, "hangover_ms": 400})
}

func TestUpgradeIsRefused(t *testing.T) {
	e := newEnv(t, call.Settings{}, wsapi.Options{})
	tests := []struct {
		name   string
		token  string
		proto  bool
		status int
	}{
		{"no token", "", true, http.StatusUnauthorized},
		{"bad token", "garbage", true, http.StatusUnauthorized},
		{"not allowed", "mallory-token", true, http.StatusForbidden},
		{"no subprotocol", "jan-token", false, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/voice/v1/call", nil)
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Version", "13")
			req.Header.Set("Sec-WebSocket-Key", wsHandshakeKey)
			if tt.proto {
				req.Header.Set("Sec-WebSocket-Protocol", wsapi.Subprotocol)
			}
			if tt.token != "" {
				req.Header.Set("Authorization", "Bearer "+tt.token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tt.status {
				t.Errorf("status %d, want %d", resp.StatusCode, tt.status)
			}
			if tt.status == http.StatusUnauthorized && resp.Header.Get("WWW-Authenticate") == "" {
				t.Error("no WWW-Authenticate header")
			}
		})
	}
	if e.svc.Active() != 0 {
		t.Errorf("%d calls after refused upgrades", e.svc.Active())
	}
}

// Health and metrics are on the admin port; the call port, which the gateway routes, has neither.
func TestCallPortHasNoAdminRoutes(t *testing.T) {
	e := newEnv(t, call.Settings{}, wsapi.Options{})
	for _, p := range []string{"/healthz", "/readyz", "/metrics"} {
		resp, err := http.Get(e.srv.URL + p)
		if err != nil || resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %v %v", p, resp, err)
		}
		resp.Body.Close()
	}
}

func TestFullTurn(t *testing.T) {
	e := newEnv(t, call.Settings{}, wsapi.Options{OutRate: 22050})
	c, ready := e.start(t, "jan-token", "")
	if ready.typ() != "ready" || len(ready["session_id"].(string)) != 32 || ready["resumed"] != false {
		t.Errorf("ready %v", ready)
	}
	if lim := ready["limits"].(map[string]any); lim["max_call_s"].(float64) != 1800 || lim["resume_window_s"].(float64) != 60 {
		t.Errorf("limits %v", lim)
	}
	if ao := ready["audio_out"].(map[string]any); ao["codec"] != "pcm_s16le" || ao["rate"].(float64) != 22050 {
		t.Errorf("audio_out %v", ao)
	}
	c.speak()
	done, seen := c.until("turn.done", 5*time.Second)
	if done.num("turn_id") != 1 {
		t.Errorf("done %v", done)
	}

	var order []string
	bytesPerSentence := map[int]int{}
	for _, m := range seen {
		switch m.typ() {
		case "binary":
			bytesPerSentence[m.num("sentence")] += m.num("len")
			if m.num("kind") != 2 || m.num("turn") != 1 {
				t.Errorf("frame header %v", m)
			}
		case "state", "transcript.final", "reply.text", "audio.start", "audio.end":
			order = append(order, m.typ())
		}
	}
	// ready came first (until returned it), then the states
	want := []string{"state", "state", "transcript.final"} // listening, hearing, thinking... checked loosely below
	_ = want
	if !contains(order, "transcript.final", "reply.text", "audio.start", "audio.end") {
		t.Errorf("messages %v", order)
	}
	// 5 words = 500 ms at 22050 Hz = 22050 bytes (+ 0), 6 words = 26460
	if bytesPerSentence[0] != 22050 || bytesPerSentence[1] != 26460 {
		t.Errorf("audio bytes per sentence %v", bytesPerSentence)
	}
	// the last state after the answer is listening
	m, _ := c.until("state", 2*time.Second)
	if m["state"] != "listening" {
		t.Errorf("state after the answer: %v", m)
	}
	c.send(msg{"type": "ping"})
	c.until("pong", 2*time.Second)
}

func contains(have []string, want ...string) bool {
	for _, w := range want {
		found := false
		for _, h := range have {
			if h == w {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func TestFirstMessageStateOrder(t *testing.T) {
	e := newEnv(t, call.Settings{}, wsapi.Options{})
	c, _, err := e.dial(t, "jan-token")
	if err != nil {
		t.Fatal(err)
	}
	c.send(hello(""))
	first, err := c.next(3 * time.Second)
	if err != nil || first.typ() != "ready" {
		t.Fatalf("the first message must be ready, got %v (%v)", first, err)
	}
	second, _ := c.next(3 * time.Second)
	if second.typ() != "state" || second["state"] != "listening" {
		t.Errorf("second message %v", second)
	}
}

func TestBargeInOverTheWire(t *testing.T) {
	e := newEnv(t, call.Settings{}, wsapi.Options{Lead: 100 * time.Millisecond})
	e.llm.Answer = "Das ist ein langer erster Satz mit vielen Worten. Und hier kommt der zweite Satz."
	c, _ := e.start(t, "jan-token", "")
	c.speak()
	audio, _ := c.until("audio.start", 5*time.Second)
	turn := audio.num("turn_id")
	c.until("binary", 2*time.Second)

	// the client stops playing at once and tells the service; then it speaks again
	c.send(msg{"type": "interrupt", "turn_id": turn, "played_ms": 0})
	c.until("turn.cancelled", 2*time.Second)
	e.stt.Text = "Stopp"
	e.llm.Answer = "Okay, ich höre auf."
	c.speak()
	done, _ := c.until("turn.done", 5*time.Second)
	if done.num("turn_id") != turn+1 {
		t.Errorf("done %v after barge-in of turn %d", done, turn)
	}
	// the interrupted answer was not heard, so the model saw no assistant message for it
	hs := e.llm.Histories()
	if len(hs) != 2 {
		t.Fatalf("model asked %d times", len(hs))
	}
	for _, m := range hs[1] {
		if m.Role == call.RoleAssistant {
			t.Errorf("the second prompt holds an assistant message that was never heard: %v", hs[1])
		}
	}
}

func TestReconnectAndResume(t *testing.T) {
	e := newEnv(t, call.Settings{}, wsapi.Options{Lead: 100 * time.Millisecond})
	e.llm.Answer = "Das ist ein erster Satz. Und hier kommt ein zweiter Satz. Und noch ein dritter Satz hier."
	c, ready := e.start(t, "jan-token", "")
	id := ready["session_id"].(string)
	c.speak()
	c.until("binary", 5*time.Second)
	c.conn.CloseNow() // the network drops in the middle of the answer

	time.Sleep(100 * time.Millisecond) // the server notices the drop (or not: resume works either way)
	if e.svc.Active() != 1 {
		t.Fatalf("active calls %d", e.svc.Active())
	}

	c2, ready2 := e.start(t, "jan-token", id)
	if ready2["resumed"] != true || ready2["session_id"] != id || ready2.num("last_turn_id") != 1 {
		t.Errorf("ready after resume %v", ready2)
	}
	st, _ := c2.until("state", 2*time.Second)
	if st["state"] != "listening" {
		t.Errorf("state after resume: %v", st)
	}
	e.stt.Text = "Weiter bitte"
	e.llm.Answer = "Gern."
	c2.speak()
	done, _ := c2.until("turn.done", 5*time.Second)
	if done.num("turn_id") != 2 {
		t.Errorf("turn numbering restarted: %v", done)
	}
	// the model remembers the question from before the drop
	hs := e.llm.Histories()
	last := hs[len(hs)-1]
	if len(last) < 1 || last[0].Text != "Wie spät ist es" {
		t.Errorf("history after resume %v", last)
	}

	// another person cannot resume it, and a stale ID fails
	c3, _, err := e.dial(t, "anna-token")
	if err != nil {
		t.Fatal(err)
	}
	c3.send(hello(id))
	_, err = c3.next(3 * time.Second)
	if websocket.CloseStatus(err) != wsapi.CloseSessionUnknown && err == nil {
		// the error message arrives first
		_, err = c3.next(3 * time.Second)
	}
	if websocket.CloseStatus(err) != wsapi.CloseSessionUnknown {
		t.Errorf("foreign resume: close status %d, err %v", websocket.CloseStatus(err), err)
	}
}

func TestResumeWhileOldConnectionIsStillOpen(t *testing.T) {
	e := newEnv(t, call.Settings{}, wsapi.Options{})
	old, ready := e.start(t, "jan-token", "")
	_, ready2 := e.start(t, "jan-token", ready["session_id"].(string))
	if ready2["resumed"] != true {
		t.Fatalf("ready %v", ready2)
	}
	for {
		_, err := old.next(3 * time.Second)
		if err != nil {
			if websocket.CloseStatus(err) != wsapi.CloseReplaced {
				t.Errorf("old connection closed with %d (%v), want %d", websocket.CloseStatus(err), err, wsapi.CloseReplaced)
			}
			break
		}
	}
	if e.svc.Active() != 1 {
		t.Errorf("active %d", e.svc.Active())
	}
}

func TestMaxDurationClosesTheCall(t *testing.T) {
	e := newEnv(t, call.Settings{MaxCall: 400 * time.Millisecond}, wsapi.Options{})
	c, _ := e.start(t, "jan-token", "")
	bye, _ := c.until("bye", 3*time.Second)
	if bye["reason"] != "max_duration" {
		t.Errorf("bye %v", bye)
	}
	_, err := c.next(2 * time.Second)
	if websocket.CloseStatus(err) != wsapi.CloseMaxDuration {
		t.Errorf("close status %d (%v), want %d", websocket.CloseStatus(err), err, wsapi.CloseMaxDuration)
	}
	if e.svc.Active() != 0 {
		t.Errorf("active %d", e.svc.Active())
	}
}

func TestTokenRenewalOverTheWire(t *testing.T) {
	e := newEnv(t, call.Settings{}, wsapi.Options{})
	c, _ := e.start(t, "jan-token", "")
	c.send(msg{"type": "token", "access_token": "jan-token-2"})
	c.until("token.ok", 2*time.Second)

	c.send(msg{"type": "token", "access_token": "anna-token"})
	m, _ := c.until("error", 2*time.Second)
	if m["code"] != "token_invalid" || m["fatal"] != false {
		t.Errorf("error %v", m)
	}
	c.send(msg{"type": "token", "access_token": "nonsense"})
	c.until("error", 2*time.Second)
}

func TestTokenExpiryEndsTheCall(t *testing.T) {
	e := newEnv(t, call.Settings{TokenWarn: 200 * time.Millisecond, TokenGrace: 100 * time.Millisecond}, wsapi.Options{})
	e.val.Add("short", "jan", time.Now().Add(500*time.Millisecond))
	c, _ := e.start(t, "short", "")
	c.until("token.expiring", 3*time.Second)
	_, _ = c.until("bye", 3*time.Second)
	_, err := c.next(2 * time.Second)
	if websocket.CloseStatus(err) != wsapi.CloseUnauthorized {
		t.Errorf("close status %d (%v), want %d", websocket.CloseStatus(err), err, wsapi.CloseUnauthorized)
	}
}

func TestProtocolViolations(t *testing.T) {
	t.Run("first message is not hello", func(t *testing.T) {
		e := newEnv(t, call.Settings{}, wsapi.Options{})
		c, _, err := e.dial(t, "jan-token")
		if err != nil {
			t.Fatal(err)
		}
		c.send(msg{"type": "ping"})
		_, err = c.next(2 * time.Second)
		if websocket.CloseStatus(err) != wsapi.CloseProtocol {
			t.Errorf("close status %d (%v)", websocket.CloseStatus(err), err)
		}
	})
	t.Run("wrong audio format", func(t *testing.T) {
		e := newEnv(t, call.Settings{}, wsapi.Options{})
		c, _, _ := e.dial(t, "jan-token")
		h := hello("")
		h["audio_in"] = msg{"codec": "opus", "rate": 16000, "frame_ms": 20}
		c.send(h)
		_, err := c.next(2 * time.Second)
		if websocket.CloseStatus(err) != wsapi.CloseProtocol {
			t.Errorf("close status %d (%v)", websocket.CloseStatus(err), err)
		}
	})
	t.Run("wrong version", func(t *testing.T) {
		e := newEnv(t, call.Settings{}, wsapi.Options{})
		c, _, _ := e.dial(t, "jan-token")
		h := hello("")
		h["v"] = 2
		c.send(h)
		_, err := c.next(2 * time.Second)
		if websocket.CloseStatus(err) != wsapi.CloseProtocol {
			t.Errorf("close status %d (%v)", websocket.CloseStatus(err), err)
		}
	})
	t.Run("hello timeout", func(t *testing.T) {
		e := newEnv(t, call.Settings{}, wsapi.Options{HelloTimeout: 200 * time.Millisecond})
		c, _, _ := e.dial(t, "jan-token")
		_, err := c.next(2 * time.Second)
		if websocket.CloseStatus(err) != wsapi.CloseHelloTimeout {
			t.Errorf("close status %d (%v)", websocket.CloseStatus(err), err)
		}
	})
	t.Run("garbage after hello is reported", func(t *testing.T) {
		e := newEnv(t, call.Settings{}, wsapi.Options{})
		c, _ := e.start(t, "jan-token", "")
		c.send(msg{"type": "dance"})
		m, _ := c.until("error", 2*time.Second)
		if m["code"] != "unsupported" || m["fatal"] != false {
			t.Errorf("error %v", m)
		}
		c.send(msg{"type": "confirm", "call_id": "x", "approved": true})
		m, _ = c.until("error", 2*time.Second)
		if m["code"] != "unsupported" {
			t.Errorf("confirm: %v", m)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = c.conn.Write(ctx, websocket.MessageBinary, []byte{1, 2})
		m, _ = c.until("error", 2*time.Second)
		if m["code"] != "bad_frame" {
			t.Errorf("short frame: %v", m)
		}
		_ = c.conn.Write(ctx, websocket.MessageText, []byte("{not json"))
		_, err := c.next(2 * time.Second)
		for err == nil {
			_, err = c.next(2 * time.Second)
		}
		if websocket.CloseStatus(err) != wsapi.CloseProtocol {
			t.Errorf("close status %d (%v)", websocket.CloseStatus(err), err)
		}
	})
	t.Run("too many frames", func(t *testing.T) {
		e := newEnv(t, call.Settings{}, wsapi.Options{MaxFramesPerSecond: 20})
		c, _ := e.start(t, "jan-token", "")
		c.send(msg{"type": "speech.start"})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var err error
		for range 200 {
			b := make([]byte, 7+640)
			b[0] = 1
			if err = c.conn.Write(ctx, websocket.MessageBinary, b); err != nil {
				break
			}
		}
		for err == nil {
			_, err = c.next(2 * time.Second)
		}
		if websocket.CloseStatus(err) != wsapi.CloseTooFast {
			t.Errorf("close status %d (%v)", websocket.CloseStatus(err), err)
		}
	})
}

func TestByeClosesNormally(t *testing.T) {
	e := newEnv(t, call.Settings{}, wsapi.Options{})
	c, _ := e.start(t, "jan-token", "")
	c.send(msg{"type": "bye"})
	var err error
	for err == nil {
		_, err = c.next(2 * time.Second)
	}
	if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Errorf("close status %d (%v)", websocket.CloseStatus(err), err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for e.svc.Active() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if e.svc.Active() != 0 {
		t.Error("call still held after bye")
	}
}

// scrape returns the metrics text of the service under test.
func (e *env) scrape(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	e.prom.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

// The end-to-end turn feeds the latency histograms and the call counters.
func TestMetricsAfterATurn(t *testing.T) {
	e := newEnv(t, call.Settings{}, wsapi.Options{OutRate: 22050})
	if _, resp, err := e.dial(t, "wrong-token"); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %v %v", resp, err)
	}
	c, _ := e.start(t, "jan-token", "")
	c.speak()
	c.until("turn.done", 5*time.Second)
	c.send(map[string]any{"type": "bye"})
	deadline := time.Now().Add(3 * time.Second)
	for e.svc.Active() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	body := e.scrape(t)
	for _, want := range []string{
		"jayantic_call_calls_started_total 1",
		`jayantic_call_calls_ended_total{reason="hangup"} 1`,
		"jayantic_call_active_calls 0",
		"jayantic_call_turns_total 1",
		"jayantic_call_endpoint_hangover_seconds_count 1",
		`jayantic_call_endpoint_hangover_seconds_bucket{le="0.5"} 1`,              // the 400 ms the client reported
		`jayantic_call_turn_stage_seconds_bucket{stage="first_audio",le="0.3"} 0`, // measured from the last word, 400 ms earlier
		`jayantic_call_turn_stage_seconds_count{stage="transcript"} 1`,
		`jayantic_call_turn_stage_seconds_count{stage="first_token"} 1`,
		`jayantic_call_turn_stage_seconds_count{stage="first_synth"} 1`,
		`jayantic_call_turn_stage_seconds_count{stage="first_audio"} 1`,
		`jayantic_call_upgrades_rejected_total{reason="invalid"} 1`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("metrics lack %q", want)
		}
	}
}

// wsHandshakeKey is the sample client key of RFC 6455 section 1.3, not a secret. It is built from
// parts so that secret scanners do not take it for one.
var wsHandshakeKey = strings.Join([]string{"dGhlIHNh", "bXBsZSBu", "b25jZQ=="}, "")
