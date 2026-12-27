package readback

import "testing"

func TestHelpers(t *testing.T) {
	tests := []struct{ name, got, want string }{
		{"clean", Clean(" a\n\tb  c "), "a b c"},
		{"shorten", Shorten("äöüäöü", 3), "äöü"},
		{"join none", Join(true, nil), ""},
		{"join one", Join(true, []string{"a"}), "a"},
		{"join three de", Join(true, []string{"a", "b", "c"}), "a, b und c"},
		{"join two en", Join(false, []string{"a", "b"}), "a and b"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, tt.got, tt.want)
		}
	}
	for _, tt := range []struct {
		de        bool
		in, want  string
		wantError bool
	}{
		{true, "2026-12-28", "28.12.2026", false},
		{false, "2026-12-28", "28 December 2026", false},
		{true, "  ", "", false},
		{true, "tomorrow", "", true},
	} {
		got, err := Date(tt.de, tt.in)
		if got != tt.want || (err != nil) != tt.wantError {
			t.Errorf("Date(%q) = %q, %v", tt.in, got, err)
		}
	}
}
