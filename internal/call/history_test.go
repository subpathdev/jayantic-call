package call

import (
	"reflect"
	"testing"
	"time"
)

func TestHeardSentences(t *testing.T) {
	clips := []spoken{{"A.", time.Second}, {"B.", 2 * time.Second}, {"C.", time.Second}}
	tests := []struct {
		name   string
		played time.Duration
		want   []string
	}{
		{"nothing", 0, nil},
		{"inside the first", 900 * time.Millisecond, nil},
		{"exactly the first", time.Second, []string{"A."}},
		{"inside the second", 2500 * time.Millisecond, []string{"A."}},
		{"two", 3 * time.Second, []string{"A.", "B."}},
		{"all", 10 * time.Second, []string{"A.", "B.", "C."}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := heardSentences(clips, tt.played); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTrimHistory(t *testing.T) {
	u := func(s string) Message { return Message{Role: RoleUser, Text: s} }
	a := func(s string) Message { return Message{Role: RoleAssistant, Text: s} }
	h := []Message{u("1"), a("1"), u("2"), a("2"), u("3")}
	tests := []struct {
		name string
		max  int
		want []Message
	}{
		{"keep all", 0, h},
		{"fits", 5, h},
		{"drop to a user message", 4, []Message{u("2"), a("2"), u("3")}},
		{"tight", 1, []Message{u("3")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := trimHistory(h, tt.max); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
