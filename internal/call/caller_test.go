package call_test

import (
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
)

func TestCallerHoldsTheNewestValidToken(t *testing.T) {
	clk := calltest.NewClock()
	jan := calltest.Caller("jan").Subject()
	identity := func(who call.Subject, token string, ttl time.Duration) call.Identity {
		var opts []call.IdentityOption
		if token != "" {
			tok, err := call.ParseToken(token)
			if err != nil {
				t.Fatal(err)
			}
			opts = append(opts, call.ForwardToken(tok))
		}
		id, err := call.NewIdentity(who, clk.Now().Add(ttl), opts...)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	c, err := call.NewCaller(identity(jan, "one", time.Minute), clk)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		tok, ok := c.Token()
		if ok != (want != "") || tok.Reveal() != want {
			t.Fatalf("token present %v, expected %q", ok, want)
		}
	}
	check("one")
	clk.Advance(time.Minute)
	check("") // expired
	if err := c.Renew(identity(jan, "two", time.Minute)); err != nil {
		t.Fatal(err)
	}
	check("two")
	if err := c.Renew(identity(calltest.Caller("anna").Subject(), "anna", time.Minute)); err == nil {
		t.Fatal("took another person's token")
	}
	check("two")
	// An identity without a forwardable token (the development validator) leaves none.
	if err := c.Renew(identity(jan, "", time.Minute)); err != nil {
		t.Fatal(err)
	}
	check("")
}
