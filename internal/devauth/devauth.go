// Package devauth is a development-only TokenValidator: it accepts one API key (the existing
// gateway key of the Android probe) as the bearer token and maps it to a fixed subject. It is off
// unless the service is started with it, and it is not a substitute for Pocket ID in production.
package devauth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/upstream"
)

// New returns a validator that accepts exactly key. Every token it accepts belongs to subject and
// "expires" ttl after it was seen, which exercises the client's token renewal like a real token.
func New(key upstream.Key, subject call.Subject, ttl time.Duration, clk call.Clock) (call.TokenValidator, error) {
	if key.IsZero() || subject.IsZero() || clk == nil {
		return nil, errors.New("devauth: key, subject and clock are required")
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("devauth: ttl %s must be positive", ttl)
	}
	return &validator{key: key, subject: subject, ttl: ttl, clk: clk}, nil
}

type validator struct {
	key     upstream.Key
	subject call.Subject
	ttl     time.Duration
	clk     call.Clock
}

func (v *validator) Validate(_ context.Context, token call.Token) (call.Identity, error) {
	if subtle.ConstantTimeCompare([]byte(token.Reveal()), []byte(v.key.Reveal())) != 1 {
		return nil, call.ErrUnauthorized
	}
	return call.NewIdentity(v.subject, v.clk.Now().Add(v.ttl))
}
