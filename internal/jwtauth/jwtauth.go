// Package jwtauth validates Pocket ID access tokens (JWTs) for the call domain's TokenValidator
// port: signature against a cached JWKS, issuer, audience, expiry and subject.
package jwtauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// Config is the validator's settings: a plain settings struct (kept: no rule of its own; New
// validates it).
type Config struct {
	// Issuer is the exact "iss" claim, e.g. https://id.subpath.de.
	Issuer string
	// Audience is the Voice API resource, e.g. https://mcp.subpath.de/voice.
	Audience string
	// JWKSURL is where the signing keys are published.
	JWKSURL string
	// Leeway is the allowed clock skew on exp and nbf (default 10 s).
	Leeway time.Duration
	// CacheTTL is how long the key set is trusted before it is fetched again (default 10 min).
	CacheTTL time.Duration
	// MinRefresh limits fetches caused by unknown key IDs (default 30 s), so garbage tokens cannot
	// make the service hammer the identity provider.
	MinRefresh time.Duration
	// HTTP is the client used for the fetch (default: 10 s timeout).
	HTTP *http.Client
}

// New returns a TokenValidator for Pocket ID tokens. Only asymmetric algorithms are accepted.
func New(cfg Config, clk call.Clock) (call.TokenValidator, error) {
	if cfg.Issuer == "" || cfg.Audience == "" {
		return nil, errors.New("jwtauth: issuer and audience are required")
	}
	u, err := url.Parse(cfg.JWKSURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("jwtauth: JWKS URL %q must be an http or https URL", cfg.JWKSURL)
	}
	if clk == nil {
		return nil, errors.New("jwtauth: clock is required")
	}
	if cfg.Leeway <= 0 {
		cfg.Leeway = 10 * time.Second
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = 10 * time.Minute
	}
	if cfg.MinRefresh <= 0 {
		cfg.MinRefresh = 30 * time.Second
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 10 * time.Second}
	}
	return &validator{cfg: cfg, clk: clk}, nil
}

var allowedAlgs = []jose.SignatureAlgorithm{jose.RS256, jose.RS384, jose.RS512, jose.ES256, jose.ES384, jose.ES512, jose.EdDSA, jose.PS256}

type validator struct {
	cfg Config
	clk call.Clock

	mu      sync.Mutex
	keys    jose.JSONWebKeySet
	fetched time.Time // last successful fetch
	tried   time.Time // last attempt, successful or not
}

func (v *validator) Validate(ctx context.Context, token call.Token) (call.Identity, error) {
	tok, err := jwt.ParseSigned(token.Reveal(), allowedAlgs)
	if err != nil {
		return nil, fmt.Errorf("%w: not a signed token", call.ErrUnauthorized)
	}
	if len(tok.Headers) != 1 {
		return nil, fmt.Errorf("%w: unexpected signature count", call.ErrUnauthorized)
	}
	key, err := v.key(ctx, tok.Headers[0].KeyID)
	if err != nil {
		return nil, err
	}
	var std jwt.Claims
	if err := tok.Claims(key, &std); err != nil {
		return nil, fmt.Errorf("%w: bad signature", call.ErrUnauthorized)
	}
	if std.Expiry == nil {
		return nil, fmt.Errorf("%w: no expiry", call.ErrUnauthorized)
	}
	exp := jwt.Expected{Issuer: v.cfg.Issuer, AnyAudience: jwt.Audience{v.cfg.Audience}, Time: v.clk.Now()}
	if err := std.ValidateWithLeeway(exp, v.cfg.Leeway); err != nil {
		return nil, fmt.Errorf("%w: %w", call.ErrUnauthorized, claimProblem(err))
	}
	subject, err := call.ParseSubject(std.Subject)
	if err != nil {
		return nil, fmt.Errorf("%w: no usable subject", call.ErrUnauthorized)
	}
	id, err := call.NewIdentity(subject, std.Expiry.Time(), call.ForwardToken(token))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", call.ErrUnauthorized, err)
	}
	return id, nil
}

// claimProblem names the failed check without echoing token content; an expired token and a wrong
// audience also match call.ErrTokenExpired and call.ErrWrongAudience.
func claimProblem(err error) error {
	switch {
	case errors.Is(err, jwt.ErrExpired):
		return fmt.Errorf("token expired: %w", call.ErrTokenExpired)
	case errors.Is(err, jwt.ErrNotValidYet):
		return errors.New("token not valid yet")
	case errors.Is(err, jwt.ErrInvalidAudience):
		return fmt.Errorf("wrong audience: %w", call.ErrWrongAudience)
	case errors.Is(err, jwt.ErrInvalidIssuer):
		return errors.New("wrong issuer")
	}
	return errors.New("claims rejected")
}

// key finds the verification key for kid, fetching the set when it is stale or the kid is unknown.
func (v *validator) key(ctx context.Context, kid string) (jose.JSONWebKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.clk.Now()
	stale := v.fetched.IsZero() || now.Sub(v.fetched) > v.cfg.CacheTTL
	if k, ok := v.find(kid); ok && !stale {
		return k, nil
	}
	if v.tried.IsZero() || now.Sub(v.tried) >= v.cfg.MinRefresh {
		v.tried = now
		if err := v.fetch(ctx); err != nil {
			if k, ok := v.find(kid); ok { // keep working on the old set if the provider is down
				return k, nil
			}
			return jose.JSONWebKey{}, fmt.Errorf("%w: cannot load signing keys: %w", call.ErrUnauthorized, err)
		}
		v.fetched = now
	}
	if k, ok := v.find(kid); ok {
		return k, nil
	}
	return jose.JSONWebKey{}, fmt.Errorf("%w: unknown signing key", call.ErrUnauthorized)
}

func (v *validator) find(kid string) (jose.JSONWebKey, bool) {
	if kid == "" && len(v.keys.Keys) == 1 {
		return v.keys.Keys[0], true
	}
	ks := v.keys.Key(kid)
	if len(ks) == 0 {
		return jose.JSONWebKey{}, false
	}
	return ks[0], true
}

func (v *validator) fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.JWKSURL, nil)
	if err != nil {
		return err
	}
	resp, err := v.cfg.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jwks: %s", resp.Status)
	}
	var set jose.JSONWebKeySet
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return fmt.Errorf("jwks: %w", err)
	}
	if len(set.Keys) == 0 {
		return errors.New("jwks: no keys")
	}
	v.keys = set
	return nil
}
