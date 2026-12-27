package call

import (
	"testing"
	"time"
	_ "time/tzdata"
)

func TestToday(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	// 23:30 UTC is already the next day in Berlin.
	now := time.Date(2026, 12, 27, 23, 30, 0, 0, time.UTC)
	for _, tt := range []struct {
		loc  *time.Location
		want string
	}{
		{time.UTC, "Heute ist Sonntag, der 2026-12-27."},
		{berlin, "Heute ist Montag, der 2026-12-28."},
	} {
		if got := today(now.In(tt.loc)); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.loc, got, tt.want)
		}
	}
}
