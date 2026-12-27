package jwtauth_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
	"github.com/subpathdev/jayantic-call/internal/jwtauth"
)

const (
	issuer   = "https://id.subpath.de"
	audience = "https://mcp.subpath.de/voice"
)

// idp is a fake identity provider: a JWKS server and a signer.
type idp struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	keys  map[string]*rsa.PrivateKey // kid -> key published in the JWKS
	fetch atomic.Int32
	down  atomic.Bool
}

func newIDP(t *testing.T) *idp {
	t.Helper()
	p := &idp{t: t, keys: map[string]*rsa.PrivateKey{}}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		p.fetch.Add(1)
		if p.down.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		var set jose.JSONWebKeySet
		for kid, k := range p.keys {
			set.Keys = append(set.Keys, jose.JSONWebKey{Key: &k.PublicKey, KeyID: kid, Algorithm: "RS256", Use: "sig"})
		}
		_ = json.NewEncoder(w).Encode(set)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *idp) newKey(kid string, publish bool) *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		p.t.Fatal(err)
	}
	if publish {
		p.mu.Lock()
		p.keys[kid] = k
		p.mu.Unlock()
	}
	return k
}

func sign(t *testing.T, key any, alg jose.SignatureAlgorithm, kid string, c jwt.Claims) call.Token {
	t.Helper()
	opts := (&jose.SignerOptions{}).WithType("JWT")
	if kid != "" {
		opts = opts.WithHeader("kid", kid)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, opts)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(signer).Claims(c).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := call.ParseToken(raw)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func claims(now time.Time) jwt.Claims {
	return jwt.Claims{
		Issuer: issuer, Subject: "user-1", Audience: jwt.Audience{audience},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(10 * time.Minute)),
	}
}

func newValidator(t *testing.T, p *idp, clk call.Clock) call.TokenValidator {
	t.Helper()
	v, err := jwtauth.New(jwtauth.Config{Issuer: issuer, Audience: audience, JWKSURL: p.srv.URL}, clk)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestValidate(t *testing.T) {
	p := newIDP(t)
	key := p.newKey("k1", true)
	other := p.newKey("k1", false) // same kid, not published
	clk := calltest.NewClock()
	v := newValidator(t, p, clk)
	now := clk.Now()

	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	mod := func(f func(*jwt.Claims)) jwt.Claims { c := claims(now); f(&c); return c }

	tests := []struct {
		name    string
		token   call.Token
		wantSub string
		wantErr bool
	}{
		{"valid", sign(t, key, jose.RS256, "k1", claims(now)), "user-1", false},
		{"expired", sign(t, key, jose.RS256, "k1", mod(func(c *jwt.Claims) { c.Expiry = jwt.NewNumericDate(now.Add(-time.Minute)) })), "", true},
		{"expired within leeway", sign(t, key, jose.RS256, "k1", mod(func(c *jwt.Claims) { c.Expiry = jwt.NewNumericDate(now.Add(-5 * time.Second)) })), "user-1", false},
		{"not yet valid", sign(t, key, jose.RS256, "k1", mod(func(c *jwt.Claims) { c.NotBefore = jwt.NewNumericDate(now.Add(time.Hour)) })), "", true},
		{"wrong audience", sign(t, key, jose.RS256, "k1", mod(func(c *jwt.Claims) { c.Audience = jwt.Audience{"https://mcp.subpath.de/mcp"} })), "", true},
		{"one of several audiences", sign(t, key, jose.RS256, "k1", mod(func(c *jwt.Claims) { c.Audience = jwt.Audience{"x", audience} })), "user-1", false},
		{"wrong issuer", sign(t, key, jose.RS256, "k1", mod(func(c *jwt.Claims) { c.Issuer = "https://evil.example" })), "", true},
		{"no subject", sign(t, key, jose.RS256, "k1", mod(func(c *jwt.Claims) { c.Subject = "" })), "", true},
		{"no expiry", sign(t, key, jose.RS256, "k1", mod(func(c *jwt.Claims) { c.Expiry = nil })), "", true},
		{"signed by another key", sign(t, other, jose.RS256, "k1", claims(now)), "", true},
		{"unknown kid", sign(t, key, jose.RS256, "nope", claims(now)), "", true},
		{"ec key is not published", sign(t, ec, jose.ES256, "k1", claims(now)), "", true},
		{"hmac with a guessable secret", sign(t, []byte("0123456789abcdef0123456789abcdef"), jose.HS256, "k1", claims(now)), "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, err := v.Validate(context.Background(), tt.token)
			if tt.wantErr {
				if !errors.Is(err, call.ErrUnauthorized) {
					t.Fatalf("want ErrUnauthorized, got %v", err)
				}
				// the metrics tell these two apart from the other refusals
				if got, want := errors.Is(err, call.ErrTokenExpired), tt.name == "expired"; got != want {
					t.Errorf("ErrTokenExpired = %v, want %v", got, want)
				}
				if got, want := errors.Is(err, call.ErrWrongAudience), tt.name == "wrong audience"; got != want {
					t.Errorf("ErrWrongAudience = %v, want %v", got, want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if id.Subject().String() != tt.wantSub || !id.ExpiresAt().After(now.Add(-time.Minute)) {
				t.Errorf("identity %s expiring %v", id.Subject(), id.ExpiresAt())
			}
		})
	}
}

// A validated login token may be sent on to tool servers (ADR-0033).
func TestValidatedTokenIsForwardable(t *testing.T) {
	p := newIDP(t)
	key := p.newKey("k1", true)
	clk := calltest.NewClock()
	token := sign(t, key, jose.RS256, "k1", claims(clk.Now()))
	id, err := newValidator(t, p, clk).Validate(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	if id.Forwardable() != token {
		t.Error("the validated token is not forwardable")
	}
}

func TestGarbageTokens(t *testing.T) {
	p := newIDP(t)
	p.newKey("k1", true)
	v := newValidator(t, p, calltest.NewClock())
	for _, raw := range []string{"abc", "a.b.c", "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ4In0.", "e30.e30.e30"} {
		tok, err := call.ParseToken(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Validate(context.Background(), tok); !errors.Is(err, call.ErrUnauthorized) {
			t.Errorf("%q: %v", raw, err)
		}
	}
}

func TestKeysAreCachedAndRotationIsFollowed(t *testing.T) {
	p := newIDP(t)
	k1 := p.newKey("k1", true)
	clk := calltest.NewClock()
	v := newValidator(t, p, clk)
	ctx := context.Background()

	for range 3 {
		if _, err := v.Validate(ctx, sign(t, k1, jose.RS256, "k1", claims(clk.Now()))); err != nil {
			t.Fatal(err)
		}
	}
	if n := p.fetch.Load(); n != 1 {
		t.Errorf("fetched %d times, want 1 (cached)", n)
	}

	// the provider rotates: a token with the new kid arrives
	k2 := p.newKey("k2", true)
	tok2 := sign(t, k2, jose.RS256, "k2", claims(clk.Now()))
	if _, err := v.Validate(ctx, tok2); !errors.Is(err, call.ErrUnauthorized) {
		t.Fatalf("a fetch less than 30 s ago must not be repeated: %v", err)
	}
	clk.Advance(31 * time.Second)
	if _, err := v.Validate(ctx, tok2); err != nil {
		t.Errorf("after the refresh interval the new key must be found: %v", err)
	}

	// the cache expires after 10 minutes
	before := p.fetch.Load()
	clk.Advance(11 * time.Minute)
	if _, err := v.Validate(ctx, sign(t, k1, jose.RS256, "k1", claims(clk.Now()))); err != nil {
		t.Fatal(err)
	}
	if p.fetch.Load() != before+1 {
		t.Errorf("stale cache was not refreshed: %d fetches", p.fetch.Load()-before)
	}
}

func TestUnknownKidsDoNotHammerTheProvider(t *testing.T) {
	p := newIDP(t)
	p.newKey("k1", true)
	k := p.newKey("x", false)
	clk := calltest.NewClock()
	v := newValidator(t, p, clk)
	for range 20 {
		_, _ = v.Validate(context.Background(), sign(t, k, jose.RS256, "x", claims(clk.Now())))
	}
	if n := p.fetch.Load(); n != 1 {
		t.Errorf("%d fetches for 20 bad tokens, want 1", n)
	}
}

func TestProviderDown(t *testing.T) {
	p := newIDP(t)
	k := p.newKey("k1", true)
	clk := calltest.NewClock()
	v := newValidator(t, p, clk)
	ctx := context.Background()

	p.down.Store(true)
	if _, err := v.Validate(ctx, sign(t, k, jose.RS256, "k1", claims(clk.Now()))); !errors.Is(err, call.ErrUnauthorized) {
		t.Errorf("no keys at all must refuse: %v", err)
	}
	p.down.Store(false)
	clk.Advance(time.Minute)
	if _, err := v.Validate(ctx, sign(t, k, jose.RS256, "k1", claims(clk.Now()))); err != nil {
		t.Fatalf("recovered provider: %v", err)
	}
	// with the cache stale and the provider down, the old keys keep working
	p.down.Store(true)
	clk.Advance(11 * time.Minute)
	if _, err := v.Validate(ctx, sign(t, k, jose.RS256, "k1", claims(clk.Now()))); err != nil {
		t.Errorf("stale keys should be used while the provider is down: %v", err)
	}
}

func TestNewChecksConfig(t *testing.T) {
	clk := calltest.NewClock()
	tests := []struct {
		name string
		cfg  jwtauth.Config
		clk  call.Clock
	}{
		{"no issuer", jwtauth.Config{Audience: audience, JWKSURL: "https://x/jwks"}, clk},
		{"no audience", jwtauth.Config{Issuer: issuer, JWKSURL: "https://x/jwks"}, clk},
		{"bad url", jwtauth.Config{Issuer: issuer, Audience: audience, JWKSURL: "nonsense"}, clk},
		{"no clock", jwtauth.Config{Issuer: issuer, Audience: audience, JWKSURL: "https://x/jwks"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := jwtauth.New(tt.cfg, tt.clk); err == nil {
				t.Error("want an error")
			}
		})
	}
}
