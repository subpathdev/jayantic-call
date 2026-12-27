package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/clock"
)

func callerWith(t *testing.T, token string, expires time.Time) context.Context {
	t.Helper()
	sub, err := call.ParseSubject("jan")
	if err != nil {
		t.Fatal(err)
	}
	var opts []call.IdentityOption
	if token != "" {
		tok, err := call.ParseToken(token)
		if err != nil {
			t.Fatal(err)
		}
		opts = append(opts, call.ForwardToken(tok))
	}
	id, err := call.NewIdentity(sub, expires, opts...)
	if err != nil {
		t.Fatal(err)
	}
	c, err := call.NewCaller(id, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	return call.WithCaller(context.Background(), c)
}

func TestWhichCredentialARequestCarries(t *testing.T) {
	key, err := ParseKey("service-key")
	if err != nil {
		t.Fatal(err)
	}
	later, past := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name, base string
		key        Key
		ctx        context.Context
		want       string
	}{
		{"caller token over https", "https://llm.example", Key{}, callerWith(t, "jan-token", later), "Bearer jan-token"},
		{"caller token to this machine", "http://127.0.0.1:1", Key{}, callerWith(t, "jan-token", later), "Bearer jan-token"},
		{"never a token over plain http", "http://llm.example", Key{}, callerWith(t, "jan-token", later), ""},
		{"a configured key wins", "https://llm.example", key, callerWith(t, "jan-token", later), "Bearer service-key"},
		{"expired token", "https://llm.example", Key{}, callerWith(t, "jan-token", past), ""},
		{"token that may not be forwarded", "https://llm.example", Key{}, callerWith(t, "", later), ""},
		{"no caller", "https://llm.example", Key{}, context.Background(), ""},
	} {
		up, err := New(tc.base, tc.key)
		if err != nil {
			t.Fatal(err)
		}
		req, err := up.NewRequest(tc.ctx, http.MethodGet, "/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("Authorization"); got != tc.want {
			t.Errorf("%s: Authorization %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCallerTokenStaysOutOfErrorsAndRedirects(t *testing.T) {
	var followed bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "bad credential "+r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	up, err := New(srv.URL, Key{})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/echo", "/moved"} {
		req, err := up.NewRequest(callerWith(t, "jan-token", time.Now().Add(time.Hour)), http.MethodGet, path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := up.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("%s: accepted", path)
		}
		if strings.Contains(err.Error(), "jan-token") {
			t.Errorf("%s: token in the error: %v", path, err)
		}
	}
	if followed {
		t.Error("redirect was followed")
	}
}
