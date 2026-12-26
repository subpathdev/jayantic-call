package call

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestStateCanGo(t *testing.T) {
	all := []State{Idle, Listening, Hearing, Thinking, Speaking, Interrupted, Reconnecting}
	allowed := map[[2]State]bool{
		{Idle, Listening}:           true,
		{Listening, Hearing}:        true,
		{Listening, Thinking}:       true, // the service's own question
		{Listening, Idle}:           true,
		{Listening, Reconnecting}:   true,
		{Hearing, Thinking}:         true,
		{Hearing, Listening}:        true,
		{Hearing, Idle}:             true,
		{Hearing, Reconnecting}:     true,
		{Thinking, Speaking}:        true,
		{Thinking, Interrupted}:     true,
		{Thinking, Listening}:       true,
		{Thinking, Idle}:            true,
		{Thinking, Reconnecting}:    true,
		{Speaking, Listening}:       true,
		{Speaking, Interrupted}:     true,
		{Speaking, Idle}:            true,
		{Speaking, Reconnecting}:    true,
		{Interrupted, Hearing}:      true,
		{Interrupted, Listening}:    true,
		{Interrupted, Idle}:         true,
		{Interrupted, Reconnecting}: true,
		{Reconnecting, Listening}:   true,
		{Reconnecting, Idle}:        true,
	}
	for _, from := range all {
		for _, to := range all {
			want := allowed[[2]State{from, to}]
			if got := from.CanGo(to); got != want {
				t.Errorf("%s -> %s: got %v, want %v", from, to, got, want)
			}
		}
	}
}

func TestNewPCM(t *testing.T) {
	tests := []struct {
		name    string
		rate    int
		data    []byte
		wantErr bool
		dur     time.Duration
	}{
		{"one second", 16000, make([]byte, 32000), false, time.Second},
		{"zero rate", 0, make([]byte, 4), true, 0},
		{"odd length", 16000, make([]byte, 3), true, 0},
		{"empty", 16000, nil, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := NewPCM(tt.rate, tt.data)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && p.Duration() != tt.dur {
				t.Errorf("duration = %v, want %v", p.Duration(), tt.dur)
			}
		})
	}
	if !(PCM{}).IsZero() || (PCM{}).Duration() != 0 {
		t.Error("zero PCM")
	}
}

func TestParseValues(t *testing.T) {
	tests := []struct {
		name  string
		parse func(string) error
		in    string
		ok    bool
	}{
		{"language de", func(s string) error { _, err := ParseLanguage(s); return err }, "de", true},
		{"language upper", func(s string) error { _, err := ParseLanguage(s); return err }, "DE", false},
		{"language long", func(s string) error { _, err := ParseLanguage(s); return err }, "deu", false},
		{"language empty", func(s string) error { _, err := ParseLanguage(s); return err }, "", false},
		{"voice ok", func(s string) error { _, err := ParseVoice(s); return err }, "de_DE-thorsten-medium", true},
		{"voice space", func(s string) error { _, err := ParseVoice(s); return err }, "a b", false},
		{"voice empty", func(s string) error { _, err := ParseVoice(s); return err }, "", false},
		{"voice long", func(s string) error { _, err := ParseVoice(s); return err }, strings.Repeat("a", 65), false},
		{"subject ok", func(s string) error { _, err := ParseSubject(s); return err }, "a1b2-c3", true},
		{"subject space", func(s string) error { _, err := ParseSubject(s); return err }, "a b", false},
		{"subject control", func(s string) error { _, err := ParseSubject(s); return err }, "a\x00", false},
		{"subject empty", func(s string) error { _, err := ParseSubject(s); return err }, "", false},
		{"call id ok", func(s string) error { _, err := ParseCallID(s); return err }, strings.Repeat("ab12", 8), true},
		{"call id short", func(s string) error { _, err := ParseCallID(s); return err }, "abc", false},
		{"call id upper", func(s string) error { _, err := ParseCallID(s); return err }, strings.Repeat("AB12", 8), false},
		{"call id not hex", func(s string) error { _, err := ParseCallID(s); return err }, strings.Repeat("zz12", 8), false},
		{"token ok", func(s string) error { _, err := ParseToken(s); return err }, "a.b.c", true},
		{"token space", func(s string) error { _, err := ParseToken(s); return err }, "a b", false},
		{"token empty", func(s string) error { _, err := ParseToken(s); return err }, "", false},
		{"token huge", func(s string) error { _, err := ParseToken(s); return err }, strings.Repeat("a", 17<<10), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.parse(tt.in); (err == nil) != tt.ok {
				t.Errorf("parse(%q): %v", tt.in, err)
			}
		})
	}
}

func TestZeroValues(t *testing.T) {
	if !(Language{}).IsZero() || !(Voice{}).IsZero() || !(Subject{}).IsZero() || !(CallID{}).IsZero() || !(TurnID{}).IsZero() || !(Token{}).IsZero() {
		t.Error("zero values must report IsZero")
	}
	if _, err := ParseTurnID(0); err == nil {
		t.Error("turn 0 accepted")
	}
	if id, err := ParseTurnID(7); err != nil || id.Seq() != 7 || id.String() != "t7" {
		t.Errorf("turn 7: %v %v", id, err)
	}
}

func TestGenerateCallID(t *testing.T) {
	a, err := GenerateCallID()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := GenerateCallID()
	if a == b {
		t.Error("two IDs are equal")
	}
	if _, err := ParseCallID(a.String()); err != nil {
		t.Errorf("a generated ID does not parse: %v", err)
	}
}

func TestTokenNeverPrints(t *testing.T) {
	tok, err := ParseToken("sekret.token.value")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{fmt.Sprint(tok), fmt.Sprintf("%v %+v %#v %s", tok, tok, tok, tok)} {
		if strings.Contains(s, "sekret") {
			t.Errorf("token leaked: %q", s)
		}
	}
}

func TestNewIdentity(t *testing.T) {
	sub, _ := ParseSubject("x")
	if _, err := NewIdentity(Subject{}, time.Now()); err == nil {
		t.Error("zero subject accepted")
	}
	if _, err := NewIdentity(sub, time.Time{}); err == nil {
		t.Error("zero expiry accepted")
	}
	id, err := NewIdentity(sub, time.Unix(100, 0))
	if err != nil || id.Subject() != sub || id.ExpiresAt().Unix() != 100 {
		t.Errorf("identity: %v %v", id, err)
	}
}
