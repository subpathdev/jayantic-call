package devauth_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
	"github.com/subpathdev/jayantic-call/internal/devauth"
	"github.com/subpathdev/jayantic-call/internal/upstream"
)

func TestValidate(t *testing.T) {
	key, _ := upstream.ParseKey("the-dev-key")
	sub, _ := call.ParseSubject("dev")
	clk := calltest.NewClock()
	v, err := devauth.New(key, sub, 10*time.Minute, clk)
	if err != nil {
		t.Fatal(err)
	}
	good, _ := call.ParseToken("the-dev-key")
	id, err := v.Validate(context.Background(), good)
	if err != nil || id.Subject() != sub || !id.ExpiresAt().Equal(clk.Now().Add(10*time.Minute)) {
		t.Errorf("good key: %v %v", id, err)
	}
	for _, raw := range []string{"the-dev-keyx", "the-dev-ke", "other"} {
		bad, _ := call.ParseToken(raw)
		if _, err := v.Validate(context.Background(), bad); !errors.Is(err, call.ErrUnauthorized) {
			t.Errorf("%q accepted: %v", raw, err)
		}
	}
}

func TestNewChecksArguments(t *testing.T) {
	key, _ := upstream.ParseKey("k")
	sub, _ := call.ParseSubject("dev")
	clk := calltest.NewClock()
	for name, f := range map[string]func() error{
		"zero key":     func() error { _, err := devauth.New(upstream.Key{}, sub, time.Minute, clk); return err },
		"zero subject": func() error { _, err := devauth.New(key, call.Subject{}, time.Minute, clk); return err },
		"zero ttl":     func() error { _, err := devauth.New(key, sub, 0, clk); return err },
		"no clock":     func() error { _, err := devauth.New(key, sub, time.Minute, nil); return err },
	} {
		if f() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
