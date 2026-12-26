// Package obslog implements the call domain's Observer port with slog. It logs the call ID and the
// subject, state changes, errors and per-turn stage latencies, and never audio or text.
package obslog

import (
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// New returns an Observer that writes to log.
func New(log *slog.Logger) call.Observer {
	return &observer{log: log, turns: map[turnKey]*turnTimes{}}
}

type turnKey struct {
	call call.CallID
	turn call.TurnID
}

type turnTimes struct {
	speechEnd, transcript, firstToken, firstSynth time.Time
}

type observer struct {
	log *slog.Logger

	mu    sync.Mutex
	turns map[turnKey]*turnTimes
}

func (o *observer) Mark(m call.Mark) {
	attrs := []any{"call", m.Call.String(), "sub", m.Subject.String()}
	if !m.Turn.IsZero() {
		attrs = append(attrs, "turn", m.Turn.String())
	}
	key := turnKey{m.Call, m.Turn}
	switch m.Kind {
	case call.MarkCallStart:
		o.log.Info("call started", append(attrs, "how", m.Detail)...)
	case call.MarkCallEnd:
		o.log.Info("call ended", append(attrs, "reason", m.Detail)...)
	case call.MarkWarmed:
		o.log.Debug("backends warmed up", append(attrs, "took", m.Detail)...)
	case call.MarkDetached:
		o.log.Info("connection lost, call kept for resume", attrs...)
	case call.MarkState:
		o.log.Debug("state", append(attrs, "change", m.Detail)...)
	case call.MarkError:
		o.log.Warn("stage failed", append(attrs, "error", truncate(m.Detail))...)
	case call.MarkBargeDetected:
		o.log.Info("interrupt", attrs...)
	case call.MarkCancelDone:
		o.log.Debug("turn cancelled", attrs...)
		o.drop(key)
	case call.MarkHeard:
		o.log.Debug("history updated", append(attrs, "kept", m.Detail)...)
		o.drop(key)
	case call.MarkTool:
		o.log.Info("tool call", append(attrs, "detail", m.Detail)...)
	case call.MarkConfirm:
		o.log.Info("confirmation", append(attrs, "detail", m.Detail)...)
	case call.MarkSpeechEnd:
		o.set(key, func(t *turnTimes) { t.speechEnd = m.At })
	case call.MarkTranscript:
		o.set(key, func(t *turnTimes) { t.transcript = m.At })
	case call.MarkFirstToken:
		o.set(key, func(t *turnTimes) { t.firstToken = m.At })
	case call.MarkFirstSynth:
		o.set(key, func(t *turnTimes) { t.firstSynth = m.At })
	case call.MarkFirstAudio:
		o.mu.Lock()
		t := o.turns[key]
		o.mu.Unlock()
		if t == nil || t.speechEnd.IsZero() {
			return
		}
		o.log.Info("first audio", append(attrs,
			"stt_ms", ms(t.transcript.Sub(t.speechEnd)),
			"first_token_ms", ms(t.firstToken.Sub(t.transcript)),
			"first_synth_ms", ms(t.firstSynth.Sub(t.firstToken)),
			"total_ms", ms(m.At.Sub(t.speechEnd)))...)
	}
}

func (o *observer) set(k turnKey, f func(*turnTimes)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	t := o.turns[k]
	if t == nil {
		t = &turnTimes{}
		o.turns[k] = t
	}
	f(t)
}

func (o *observer) drop(k turnKey) {
	o.mu.Lock()
	delete(o.turns, k)
	o.mu.Unlock()
}

func ms(d time.Duration) int64 { return d.Milliseconds() }

// truncate keeps an error text short; backend errors carry at most the start of a response body.
func truncate(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 200 {
		return s[:200]
	}
	return s
}
