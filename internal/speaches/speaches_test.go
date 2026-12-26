package speaches

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/subpathdev/jayantic-call/internal/call"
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
