package ollama

import (
	"context"
	"errors"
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

func TestStreamParsesSSE(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		io.WriteString(w, `data: {"choices":[{"delta":{"role":"assistant","content":""}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"Hal"}}]}`+"\n\n")
		io.WriteString(w, ": keep-alive\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"lo"}}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	s, err := NewChat(fakeGW{srv.URL}, "m").Stream(context.Background(), []call.Message{{Role: call.RoleUser, Text: "Hi"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var got string
	for {
		p, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got += p
	}
	if got != "Hallo" {
		t.Errorf("got %q", got)
	}
	for _, want := range []string{`"reasoning_effort":"none"`, `"stream":true`, `"role":"user"`} {
		if !strings.Contains(gotBody, want) {
			t.Errorf("request %s lacks %s", gotBody, want)
		}
	}
}

func TestStreamErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `data: {"error":{"message":"model gone"}}`+"\n\n")
	}))
	defer srv.Close()
	s, _ := NewChat(fakeGW{srv.URL}, "m").Stream(context.Background(), nil)
	defer s.Close()
	if _, err := s.Next(); err == nil || !strings.Contains(err.Error(), "model gone") {
		t.Errorf("err = %v", err)
	}
}

func TestCancelEndsStream(t *testing.T) {
	released := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"a"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // the server notices the closed connection
		close(released)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	s, err := NewChat(fakeGW{srv.URL}, "m").Stream(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Next(); p != "a" {
		t.Fatalf("first piece %q", p)
	}
	s.Close()
	cancel()
	<-released
}
