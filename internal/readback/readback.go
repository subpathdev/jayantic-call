// Package readback holds what the tool catalogues share to turn a tool's arguments into the question
// the service speaks before a change: strict decoding (so that what is spoken is what runs) and the
// wording helpers for German and English.
package readback

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// Decode reads the arguments strictly: a field the service cannot read back is an error.
func Decode(args call.ToolArgs, v any) error {
	dec := json.NewDecoder(bytes.NewReader(args.JSON()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("arguments: %w", err)
	}
	return nil
}

// Pick returns the German or the English wording.
func Pick(de bool, german, english string) string {
	if de {
		return german
	}
	return english
}

// Clean makes text from the model safe to speak: no control characters, one line, at most 80 runes.
func Clean(s string) string { return Shorten(s, 80) }

// Shorten is Clean with a limit of the caller's choice.
func Shorten(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max])
	}
	return s
}

// Join lists parts the way they are spoken: "a, b und c".
func Join(de bool, parts []string) string {
	and := Pick(de, " und ", " and ")
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + and + parts[len(parts)-1]
}

// Date reads a YYYY-MM-DD date and says it the way it is spoken ("28.12.2026" or "28 December
// 2026"); "" stays "".
func Date(de bool, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return "", fmt.Errorf("date %q is not YYYY-MM-DD", Clean(s))
	}
	if de {
		return t.Format("2.1.2006"), nil
	}
	return t.Format("2 January 2006"), nil
}
