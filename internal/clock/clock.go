// Package clock provides the real time for the call domain's Clock port.
package clock

import (
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
)

type system struct{}

func (system) Now() time.Time                         { return time.Now() }
func (system) After(d time.Duration) <-chan time.Time { return time.After(d) }

// System returns a call.Clock backed by the time package.
func System() call.Clock { return system{} }
