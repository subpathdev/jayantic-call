// Package upstream reaches the speech and model backends over HTTP, with an optional API key read
// from a file at run time.
package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Key is a backend API key. It prints redacted, so it cannot land in a log by accident.
type Key struct{ s string }

// ParseKey rejects blank keys and keys with white space or control characters.
func ParseKey(s string) (Key, error) {
	if s == "" {
		return Key{}, errors.New("upstream: empty API key")
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return Key{}, errors.New("upstream: API key contains white space or a control character")
		}
	}
	return Key{s: s}, nil
}

// LoadKey reads the key from a file (white space around it is ignored). The error never holds the key.
func LoadKey(path string) (Key, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Key{}, fmt.Errorf("upstream: read key file: %w", err)
	}
	return ParseKey(strings.TrimSpace(string(b)))
}

// String is always "Key(redacted)".
func (Key) String() string { return "Key(redacted)" }

// GoString is always "Key(redacted)".
func (Key) GoString() string { return "Key(redacted)" }

// IsZero reports whether k was not made by ParseKey.
func (k Key) IsZero() bool { return k.s == "" }

// Reveal returns the key text for the code that compares it (the development validator).
func (k Key) Reveal() string { return k.s }

// Upstream makes requests to one backend.
type Upstream interface {
	// NewRequest builds a request for a path such as "/v1/audio/speech".
	NewRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error)
	// Do sends it. A non-2xx status becomes an error holding the first bytes of the body.
	Do(req *http.Request) (*http.Response, error)
}

// New returns an Upstream for a base URL such as https://ollama.home.subpath.de or
// http://voice-router:8080. The zero Key sends no Authorization header. Connections are kept open
// between requests, but idle ones are closed after 30 s: an open idle connection to the GPU box's
// waker counts as busy there.
func New(base string, key Key) (Upstream, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("upstream: base URL %q must be an http or https URL", base)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 8
	tr.IdleConnTimeout = 30 * time.Second
	return &up{base: strings.TrimRight(u.String(), "/"), key: key, c: &http.Client{Transport: tr}}, nil
}

type up struct {
	base string
	key  Key
	c    *http.Client
}

func (g *up) NewRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, body)
	if err != nil {
		return nil, err
	}
	if !g.key.IsZero() {
		req.Header.Set("Authorization", "Bearer "+g.key.s)
	}
	return req, nil
}

func (g *up) Do(req *http.Request) (*http.Response, error) {
	resp, err := g.c.Do(req)
	if err != nil {
		return nil, redact(err, g.key)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, &StatusError{Code: resp.StatusCode, text: fmt.Sprintf("%s %s: %s: %s", req.Method, req.URL.Path, resp.Status, strings.TrimSpace(string(b)))}
	}
	return resp, nil
}

// redact keeps the key out of an error text.
func redact(err error, key Key) error {
	if key.s != "" && strings.Contains(err.Error(), key.s) {
		return errors.New("request failed (details hidden: they contained the API key)")
	}
	return err
}

// StatusError is a non-2xx answer of a backend.
type StatusError struct {
	Code int
	text string
}

func (e *StatusError) Error() string { return e.text }

// StatusCode is the HTTP status of the answer.
func (e *StatusError) StatusCode() int { return e.Code }

// Retryable reports whether repeating an idempotent request may help: the gateway or a backend
// failed (502, 503, 504) or the connection broke (a pooled connection that the other side had
// already closed). A cancelled or timed-out request is not retryable.
func Retryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code == http.StatusBadGateway || se.Code == http.StatusServiceUnavailable || se.Code == http.StatusGatewayTimeout
	}
	return true // a transport error: the request never completed
}
