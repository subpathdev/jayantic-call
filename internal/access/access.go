// Package access implements the call domain's Access port: the per-person allow-list of ADR-0030.
package access

import (
	"context"
	"fmt"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// NewAllowList admits only the given people. An empty list admits every person with a valid token
// (Pocket ID already limits who gets one to the group "voice"); a list is the second lock.
func NewAllowList(subjects []call.Subject) call.Access {
	set := make(map[call.Subject]struct{}, len(subjects))
	for _, s := range subjects {
		set[s] = struct{}{}
	}
	return allowList{set: set}
}

type allowList struct{ set map[call.Subject]struct{} }

func (a allowList) Authorize(_ context.Context, subject call.Subject) error {
	if len(a.set) == 0 {
		return nil
	}
	if _, ok := a.set[subject]; !ok {
		return fmt.Errorf("%w: person is not on the allow-list", call.ErrForbidden)
	}
	return nil
}
