package mcpclient

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/upstream"
)

// Auth is how the requests to one endpoint are authenticated. Make one with CallerToken or
// ServiceKey.
type Auth interface {
	// ready says whether the caller can be authenticated right now.
	ready(c call.Caller) error
	// check refuses an endpoint the credential must not be sent to.
	check(endpoint *url.URL) error
	// sessionKey says which callers may share an MCP session.
	sessionKey(c call.Caller) any
	// transport adds the credential to the requests of one session.
	transport(base http.RoundTripper, c call.Caller) http.RoundTripper
}

var errNoToken = errors.New("no valid login token")

// CallerToken sends the caller's own login token (ADR-0033). The endpoint must be https, or http
// on this machine (for tests): the token is the person.
func CallerToken() Auth { return callerToken{} }

type callerToken struct{}

func (callerToken) check(u *url.URL) error {
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "https" || u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()) {
		return nil
	}
	return fmt.Errorf("mcpclient: endpoint %q gets login tokens and must be https", u.Redacted())
}

func (callerToken) ready(c call.Caller) error {
	if _, ok := c.Token(); !ok {
		return errNoToken
	}
	return nil
}

func (callerToken) sessionKey(c call.Caller) any { return c }

func (callerToken) transport(base http.RoundTripper, c call.Caller) http.RoundTripper {
	return tokenTripper{base: base, caller: c}
}

type tokenTripper struct {
	base   http.RoundTripper
	caller call.Caller
}

// RoundTrip reads the token anew for every request, because the person renews it during a call.
// Without a valid one nothing is sent.
func (t tokenTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	token, ok := t.caller.Token()
	if !ok {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, errNoToken
	}
	return send(t.base, r, token.Reveal(), nil)
}

// ServiceKey sends the service's own gateway key (the zero Key sends none) and the caller's subject
// in the header X-Authenticated-Subject (ADR-0032).
func ServiceKey(key upstream.Key) Auth { return serviceKey{key: key} }

type serviceKey struct{ key upstream.Key }

func (serviceKey) ready(call.Caller) error { return nil }

func (serviceKey) check(*url.URL) error { return nil }

func (serviceKey) sessionKey(c call.Caller) any { return c.Subject() }

func (s serviceKey) transport(base http.RoundTripper, c call.Caller) http.RoundTripper {
	return keyTripper{base: base, key: s.key, subject: c.Subject().String()}
}

type keyTripper struct {
	base    http.RoundTripper
	key     upstream.Key
	subject string
}

func (k keyTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	bearer := ""
	if !k.key.IsZero() {
		bearer = k.key.Reveal()
	}
	return send(k.base, r, bearer, map[string]string{"X-Authenticated-Subject": k.subject})
}

// send adds the headers to a copy of the request and keeps the credential out of error texts.
func send(base http.RoundTripper, r *http.Request, bearer string, headers map[string]string) (*http.Response, error) {
	r = r.Clone(r.Context())
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	resp, err := base.RoundTrip(r)
	if err != nil && bearer != "" && strings.Contains(err.Error(), bearer) {
		return nil, errors.New("request failed (details hidden: they contained the credential)")
	}
	return resp, err
}
