package speaches

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/upstream"
)

type fakeGW struct{ url string }

func (f fakeGW) NewRequest(ctx context.Context, m, p string, b io.Reader) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, m, f.url+p, b)
}
func (f fakeGW) Do(r *http.Request) (*http.Response, error) { return http.DefaultClient.Do(r) }

func TestTranscribe(t *testing.T) {
	var fields = map[string]string{}
	var fileLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
		}
		for k, v := range r.MultipartForm.Value {
			fields[k] = v[0]
		}
		f, _, _ := r.FormFile("file")
		b, _ := io.ReadAll(f)
		fileLen = len(b)
		io.WriteString(w, `{"text":" Hallo Welt. "}`)
	}))
	defer srv.Close()
	pcm, _ := call.NewPCM(16000, make([]byte, 3200))
	lang, _ := call.ParseLanguage("de")
	got, err := NewTranscriber(fakeGW{srv.URL}, "whisper-x").Transcribe(context.Background(), pcm, lang)
	if err != nil || got != "Hallo Welt." {
		t.Fatalf("got %q, err %v", got, err)
	}
	if fields["model"] != "whisper-x" || fields["language"] != "de" || fileLen != 44+3200 {
		t.Errorf("fields %v, file %d bytes", fields, fileLen)
	}
}

func TestSynthesize(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Write(make([]byte, 22050*2)) // one second
	}))
	defer srv.Close()
	s, err := NewSynthesizer(fakeGW{srv.URL}, 22050)
	if err != nil {
		t.Fatal(err)
	}
	lang, _ := call.ParseLanguage("de")
	pcm, err := s.Synthesize(context.Background(), "Hallo.", lang, call.Voice{})
	if err != nil || pcm.Duration().Seconds() != 1 {
		t.Fatalf("pcm %v, err %v", pcm.Duration(), err)
	}
	for _, want := range []string{`"model":"auto"`, `"response_format":"pcm"`, `"input":"Hallo."`} {
		if !strings.Contains(body, want) {
			t.Errorf("request %s lacks %s", body, want)
		}
	}
}

func realUpstream(t *testing.T, url string) upstream.Upstream {
	t.Helper()
	u, err := upstream.New(url, upstream.Key{})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestSynthesizeRetriesOnceOnTransientFailure(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		wantCalls int
		wantErr   bool
	}{
		{"502 then ok", http.StatusBadGateway, 2, false},
		{"503 then ok", http.StatusServiceUnavailable, 2, false},
		{"400 is final", http.StatusBadRequest, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					http.Error(w, "upstream_error EOF", tt.status)
					return
				}
				w.Write(make([]byte, 441*2))
			}))
			defer srv.Close()
			s, _ := NewSynthesizer(realUpstream(t, srv.URL), 22050)
			lang, _ := call.ParseLanguage("de")
			_, err := s.Synthesize(context.Background(), "Hallo.", lang, call.Voice{})
			if (err != nil) != tt.wantErr || calls != tt.wantCalls {
				t.Errorf("err %v, %d calls, want error %v and %d calls", err, calls, tt.wantErr, tt.wantCalls)
			}
		})
	}
}

func TestTranscribeRetriesOnceAndSendsTheBodyAgain(t *testing.T) {
	var lens []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
		}
		f, _, _ := r.FormFile("file")
		b, _ := io.ReadAll(f)
		lens = append(lens, len(b))
		if len(lens) == 1 {
			http.Error(w, "boom", http.StatusBadGateway)
			return
		}
		io.WriteString(w, `{"text":"ok"}`)
	}))
	defer srv.Close()
	pcm, _ := call.NewPCM(16000, make([]byte, 3200))
	lang, _ := call.ParseLanguage("de")
	got, err := NewTranscriber(realUpstream(t, srv.URL), "m").Transcribe(context.Background(), pcm, lang)
	if err != nil || got != "ok" || len(lens) != 2 || lens[0] != lens[1] {
		t.Errorf("got %q, %v, file sizes %v", got, err, lens)
	}
}

func TestNoRetryAfterCancel(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { cancel() }()
	s, _ := NewSynthesizer(realUpstream(t, srv.URL), 22050)
	lang, _ := call.ParseLanguage("de")
	if _, err := s.Synthesize(ctx, "Hallo.", lang, call.Voice{}); err == nil {
		t.Error("want an error")
	}
	if calls > 1 {
		t.Errorf("%d calls after a cancel", calls)
	}
}
