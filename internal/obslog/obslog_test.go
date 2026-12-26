package obslog_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/obslog"
)

func TestLogsLatencyAndNeverText(t *testing.T) {
	var buf bytes.Buffer
	o := obslog.New(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	id, _ := call.GenerateCallID()
	sub, _ := call.ParseSubject("jan")
	turn, _ := call.ParseTurnID(1)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mark := func(k call.MarkKind, d time.Duration, detail string) {
		o.Mark(call.Mark{Call: id, Subject: sub, Turn: turn, Kind: k, At: t0.Add(d), Detail: detail})
	}
	mark(call.MarkCallStart, 0, "new")
	mark(call.MarkSpeechEnd, 0, "")
	mark(call.MarkTranscript, 300*time.Millisecond, "")
	mark(call.MarkFirstToken, 400*time.Millisecond, "")
	mark(call.MarkFirstSynth, 650*time.Millisecond, "")
	mark(call.MarkFirstAudio, 660*time.Millisecond, "")
	mark(call.MarkError, 0, "stt: "+strings.Repeat("x", 500))
	mark(call.MarkCallEnd, 0, "bye")

	out := buf.String()
	for _, want := range []string{`"total_ms":660`, `"stt_ms":300`, `"first_token_ms":100`, `"first_synth_ms":250`, id.String(), `"sub":"jan"`, `"reason":"bye"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, strings.Repeat("x", 300)) {
		t.Error("error text was not truncated")
	}
}
