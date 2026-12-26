package access_test

import (
	"context"
	"errors"
	"testing"

	"github.com/subpathdev/jayantic-call/internal/access"
	"github.com/subpathdev/jayantic-call/internal/call"
)

func subj(t *testing.T, s string) call.Subject {
	t.Helper()
	x, err := call.ParseSubject(s)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func TestAllowList(t *testing.T) {
	tests := []struct {
		name    string
		list    []string
		subject string
		allowed bool
	}{
		{"empty list admits everybody", nil, "anyone", true},
		{"listed", []string{"jan", "anna"}, "anna", true},
		{"not listed", []string{"jan", "anna"}, "mallory", false},
		{"case matters", []string{"jan"}, "Jan", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var subs []call.Subject
			for _, s := range tt.list {
				subs = append(subs, subj(t, s))
			}
			err := access.NewAllowList(subs).Authorize(context.Background(), subj(t, tt.subject))
			if tt.allowed && err != nil {
				t.Errorf("refused: %v", err)
			}
			if !tt.allowed && !errors.Is(err, call.ErrForbidden) {
				t.Errorf("want ErrForbidden, got %v", err)
			}
		})
	}
}
