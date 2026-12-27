package call

import (
	"errors"
	"sync"
	"time"
)

// Caller is the person a tool is called for.
type Caller interface {
	Subject() Subject
	// Token is the person's own, still valid login token, for a tool server that is reached as the
	// person (ADR-0033). It reports false if there is none: none that may be forwarded, or the last
	// one has expired.
	Token() (Token, bool)
}

// LiveCaller is the Caller of one call: it holds the newest token the person has sent.
type LiveCaller interface {
	Caller
	// Renew takes over the token of a newer identity of the same person.
	Renew(id Identity) error
}

// NewCaller returns the caller of a call.
func NewCaller(id Identity, clk Clock) (LiveCaller, error) {
	if id == nil || id.Subject().IsZero() || clk == nil {
		return nil, errors.New("caller: identity and clock are required")
	}
	c := &caller{subject: id.Subject(), clk: clk}
	return c, c.Renew(id)
}

type caller struct {
	subject Subject
	clk     Clock

	mu      sync.Mutex
	token   Token
	expires time.Time
}

func (c *caller) Subject() Subject { return c.subject }

func (c *caller) Token() (Token, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token.IsZero() || !c.clk.Now().Before(c.expires) {
		return Token{}, false
	}
	return c.token, true
}

func (c *caller) Renew(id Identity) error {
	if id == nil || id.Subject() != c.subject {
		return errors.New("caller: identity of another person")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token, c.expires = id.Forwardable(), id.ExpiresAt()
	return nil
}

// tokenless is the Caller of a session that was given no token to forward.
type tokenless struct{ subject Subject }

func (t tokenless) Subject() Subject     { return t.subject }
func (t tokenless) Token() (Token, bool) { return Token{}, false }
