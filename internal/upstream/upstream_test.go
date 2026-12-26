package upstream

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestKeyNeverPrints(t *testing.T) {
	k, err := ParseKey("sekret123")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{fmt.Sprint(k), fmt.Sprintf("%v %+v %#v %s", k, k, k, k)} {
		if strings.Contains(s, "sekret123") {
			t.Errorf("key leaked: %q", s)
		}
	}
}

func TestParseKey(t *testing.T) {
	for in, ok := range map[string]bool{"abc": true, "": false, "a b": false, "a\nb": false} {
		if _, err := ParseKey(in); (err == nil) != ok {
			t.Errorf("ParseKey(%q): %v", in, err)
		}
	}
}

func TestNewURLs(t *testing.T) {
	k, _ := ParseKey("x")
	tests := []struct {
		base string
		ok   bool
	}{{"https://example.org", true}, {"http://voice-router:8080", true}, {"ftp://x", false}, {"nonsense", false}}
	for _, tt := range tests {
		if _, err := New(tt.base, k); (err == nil) != tt.ok {
			t.Errorf("New(%q): %v", tt.base, err)
		}
	}
}

func TestAuthorizationHeaderAndErrors(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		if r.URL.Path == "/bad" {
			http.Error(w, "nope", http.StatusTeapot)
			return
		}
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	k, _ := ParseKey("sekret123")
	for _, tt := range []struct {
		key  Key
		want string
	}{{k, "Bearer sekret123"}, {Key{}, ""}} {
		u, err := New(srv.URL, tt.key)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := u.NewRequest(context.Background(), "GET", "/", nil)
		resp, err := u.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if auth != tt.want {
			t.Errorf("Authorization = %q, want %q", auth, tt.want)
		}
	}
	u, _ := New(srv.URL, Key{})
	req, _ := u.NewRequest(context.Background(), "GET", "/bad", nil)
	if _, err := u.Do(req); err == nil || !strings.Contains(err.Error(), "418") {
		t.Errorf("want a 418 error, got %v", err)
	}
}

func TestRetryable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"cancelled", context.Canceled, false},
		{"deadline", fmt.Errorf("x: %w", context.DeadlineExceeded), false},
		{"502", &StatusError{Code: 502}, true},
		{"503", &StatusError{Code: 503}, true},
		{"504", &StatusError{Code: 504}, true},
		{"400", &StatusError{Code: 400}, false},
		{"401", &StatusError{Code: 401}, false},
		{"500", &StatusError{Code: 500}, false},
		{"transport", io.ErrUnexpectedEOF, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Retryable(tt.err); got != tt.want {
				t.Errorf("Retryable(%v) = %v", tt.err, got)
			}
		})
	}
}
