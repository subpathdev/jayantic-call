package callclient_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/callclient"
	"github.com/subpathdev/jayantic-call/internal/calltest"
	"github.com/subpathdev/jayantic-call/internal/clock"
	"github.com/subpathdev/jayantic-call/internal/wav"
	"github.com/subpathdev/jayantic-call/internal/wsapi"
)

// tone is a loud sine wave: the endpointer takes it for speech.
func tone(d time.Duration) []byte {
	n := int(d.Seconds() * 16000)
	b := make([]byte, 2*n)
	for i := range n {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(int16(12000*math.Sin(2*math.Pi*440*float64(i)/16000))))
	}
	return b
}

func writeWAV(t *testing.T, name string, parts ...[]byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, wav.Encode(16000, bytes.Join(parts, nil)), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

type server struct {
	url string
	llm *calltest.LLM
	svc call.Service
}

func newServer(t *testing.T, answer string) *server {
	t.Helper()
	val := calltest.NewValidator()
	val.Add("tok", "jan", time.Now().Add(time.Hour))
	llm := &calltest.LLM{Answer: answer}
	svc, err := call.NewService(call.Settings{IdleCheck: -1, Chunker: call.ChunkerOptions{MinWords: 3}}, call.Deps{
		Transcriber: &calltest.STT{Text: "Erzähl mir etwas"}, Chat: llm, Synthesizer: &calltest.TTS{}, Validator: val,
		Access: calltest.Deny{}, Clock: clock.System(), Observer: &calltest.Marks{},
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := wsapi.NewHandler(svc, wsapi.Options{Lead: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() { svc.Shutdown(); srv.Close() })
	return &server{url: "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/call", llm: llm, svc: svc}
}

func newClient(t *testing.T, url string, mod func(*callclient.Options), src func(callclient.Client) callclient.Source) (callclient.Client, callclient.Source) {
	t.Helper()
	tok, _ := call.ParseToken("tok")
	opt := callclient.Options{URL: url, Token: tok, Speaker: callclient.NewVirtualSpeaker(), Hangover: 300 * time.Millisecond}
	if mod != nil {
		mod(&opt)
	}
	cl, err := callclient.New(opt)
	if err != nil {
		t.Fatal(err)
	}
	s := src(cl)
	t.Cleanup(s.Close)
	return cl, s
}

func TestClientMeasuresAQuestion(t *testing.T) {
	srv := newServer(t, "Das ist der erste Satz. Und hier kommt der zweite Satz.")
	f := writeWAV(t, "q.wav", tone(time.Second))
	cl, src := newClient(t, srv.url, nil, func(callclient.Client) callclient.Source {
		s, err := callclient.NewWAVSequence([]string{f}, 0, 500*time.Millisecond, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := cl.Run(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	times := res.Times()
	if len(times) != 1 {
		t.Fatalf("%d turns with audio: %+v", len(times), res.Turns)
	}
	tt := times[0]
	// hangover 300 ms, then the fakes answer at once; first audio must come soon after
	if tt.EndpointMS < 250 || tt.EndpointMS > 500 || tt.FirstAudioMS < tt.EndpointMS || tt.FirstAudioMS > 900 {
		t.Errorf("times %+v", tt)
	}
	var sb strings.Builder
	res.Summary(&sb)
	if !strings.Contains(sb.String(), "last word to first audio") {
		t.Errorf("summary:\n%s", sb.String())
	}
	if err := res.WriteJSON(&sb); err != nil {
		t.Error(err)
	}
}

func TestClientBargesIn(t *testing.T) {
	srv := newServer(t, strings.Repeat("Das ist ein ziemlich langer Satz zum Zuhören. ", 6))
	// a question, 2.5 s of silence (the answer starts), then the interruption
	f := writeWAV(t, "b.wav", tone(time.Second), make([]byte, 16000*2*5/2), tone(1500*time.Millisecond))
	cl, src := newClient(t, srv.url, nil, func(callclient.Client) callclient.Source {
		s, err := callclient.NewWAVSequence([]string{f}, 0, 500*time.Millisecond, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := cl.Run(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Barges) != 1 {
		t.Fatalf("%d barge-ins; turns %+v", len(res.Barges), res.Turns)
	}
	b := res.Barges[0]
	if d := b.Detected.Sub(b.Onset); d < 200*time.Millisecond || d > 400*time.Millisecond {
		t.Errorf("onset to detected %v, want about the 250 ms debounce", d)
	}
	if b.Stopped.Sub(b.Detected) > 50*time.Millisecond || b.Cancelled.IsZero() {
		t.Errorf("barge %+v", b)
	}
	if len(res.Turns) != 2 || res.Turns[1].FirstAudio.IsZero() {
		t.Errorf("the interruption must get its own answer: %+v", res.Turns)
	}
	hs := srv.llm.Histories()
	if len(hs) != 2 {
		t.Fatalf("model asked %d times", len(hs))
	}
}

func TestClientResumesAfterADrop(t *testing.T) {
	srv := newServer(t, strings.Repeat("Das ist ein ziemlich langer Satz zum Zuhören. ", 6))
	f1 := writeWAV(t, "a.wav", tone(time.Second))
	f2 := writeWAV(t, "b.wav", tone(time.Second))
	cl, src := newClient(t, srv.url, func(o *callclient.Options) { o.DropAfterAudio = 300 * time.Millisecond },
		func(cl callclient.Client) callclient.Source {
			// the second question comes after the drop, once the client is back
			s, err := callclient.NewWAVSequence([]string{f1, f2}, 0, 500*time.Millisecond, func(ctx context.Context) error {
				time.Sleep(2 * time.Second)
				return cl.WaitIdle(ctx)
			})
			if err != nil {
				t.Fatal(err)
			}
			return s
		})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	res, err := cl.Run(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Reconnects) != 1 || !res.Reconnects[0].Resumed {
		t.Fatalf("reconnects %+v", res.Reconnects)
	}
	if got := res.Reconnects[0].Ready.Sub(res.Reconnects[0].Dropped); got > 3*time.Second {
		t.Errorf("resume took %v", got)
	}
	var withAudio int
	for _, tu := range res.Turns {
		if !tu.FirstAudio.IsZero() {
			withAudio++
		}
	}
	if withAudio < 2 {
		t.Errorf("the second question after the resume got no answer: %+v", res.Turns)
	}
}

func TestNewChecksOptions(t *testing.T) {
	if _, err := callclient.New(callclient.Options{}); err == nil {
		t.Error("empty options accepted")
	}
}

func TestSourceNeedsWAV(t *testing.T) {
	if _, err := callclient.NewWAVSequence(nil, 0, 0, nil); err == nil {
		t.Error("no files accepted")
	}
	p := filepath.Join(t.TempDir(), "x.wav")
	_ = os.WriteFile(p, wav.Encode(8000, make([]byte, 100)), 0o600)
	if _, err := callclient.NewWAVSequence([]string{p}, 0, 0, nil); err == nil || !strings.Contains(err.Error(), "16000") {
		t.Errorf("wrong rate: %v", err)
	}
}
