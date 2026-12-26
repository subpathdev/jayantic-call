package callclient

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"time"
)

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// TurnTimes are the latencies of one turn in milliseconds, from the last voiced frame.
type TurnTimes struct {
	Turn         uint32  `json:"turn"`
	EndpointMS   float64 `json:"endpoint_ms"`
	TranscriptMS float64 `json:"transcript_ms"`
	FirstAudioMS float64 `json:"first_audio_ms"`
}

// Times returns the latencies of the turns that got audio.
func (r Result) Times() []TurnTimes {
	var out []TurnTimes
	for _, t := range r.Turns {
		if t.FirstAudio.IsZero() || t.VoiceEnd.IsZero() {
			continue
		}
		out = append(out, TurnTimes{Turn: t.ID, EndpointMS: ms(t.SpeechEnd.Sub(t.VoiceEnd)),
			TranscriptMS: ms(t.Transcript.Sub(t.VoiceEnd)), FirstAudioMS: ms(t.FirstAudio.Sub(t.VoiceEnd))})
	}
	return out
}

// Summary prints the measurements of a call.
func (r Result) Summary(w io.Writer) {
	times := r.Times()
	fmt.Fprintf(w, "\ncall lasted %.1f s, %d turns with audio, close code %d, end reason %q\n", r.Duration.Seconds(), len(times), r.CloseCode, r.EndReason)
	if len(times) > 0 {
		fmt.Fprintln(w, "\nlast word to first audio (ms since the last voiced frame):")
		fmt.Fprintf(w, "%6s %10s %12s %12s\n", "turn", "endpoint", "transcript", "first audio")
		var ep, tr, fa []float64
		for _, t := range times {
			fmt.Fprintf(w, "%6d %10.0f %12.0f %12.0f\n", t.Turn, t.EndpointMS, t.TranscriptMS, t.FirstAudioMS)
			ep, tr, fa = append(ep, t.EndpointMS), append(tr, t.TranscriptMS), append(fa, t.FirstAudioMS)
		}
		fmt.Fprintf(w, "%6s %10.0f %12.0f %12.0f   (mean)\n", "", mean(ep), mean(tr), mean(fa))
		fmt.Fprintf(w, "%6s %10.0f %12.0f %12.0f   (min)\n", "", slices.Min(ep), slices.Min(tr), slices.Min(fa))
		fmt.Fprintf(w, "%6s %10.0f %12.0f %12.0f   (max)\n", "", slices.Max(ep), slices.Max(tr), slices.Max(fa))
	}
	for _, b := range r.Barges {
		fmt.Fprintf(w, "\nbarge-in on turn %d: voice onset to detected %.0f ms, detected to playback stopped %.1f ms", b.Turn, ms(b.Detected.Sub(b.Onset)), ms(b.Stopped.Sub(b.Detected)))
		if !b.Cancelled.IsZero() && !b.Sent.IsZero() {
			fmt.Fprintf(w, ", interrupt sent to turn.cancelled %.0f ms", ms(b.Cancelled.Sub(b.Sent)))
		}
		fmt.Fprintf(w, ", reported played %d ms\n", b.PlayedMS)
	}
	for _, rc := range r.Reconnects {
		fmt.Fprintf(w, "\nreconnect: dropped to ready %.0f ms, resumed=%v\n", ms(rc.Ready.Sub(rc.Dropped)), rc.Resumed)
	}
}

func mean(v []float64) float64 {
	var s float64
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

// WriteJSON writes the numbers for further processing.
func (r Result) WriteJSON(w io.Writer) error {
	type barge struct {
		Turn            uint32  `json:"turn"`
		OnsetToDetectMS float64 `json:"onset_to_detected_ms"`
		StopMS          float64 `json:"detected_to_stopped_ms"`
		CancelMS        float64 `json:"interrupt_to_cancelled_ms"`
		PlayedMS        int64   `json:"played_ms"`
	}
	type reconnect struct {
		MS      float64 `json:"dropped_to_ready_ms"`
		Resumed bool    `json:"resumed"`
	}
	out := struct {
		DurationS  float64     `json:"duration_s"`
		CloseCode  int         `json:"close_code"`
		EndReason  string      `json:"end_reason"`
		Turns      []TurnTimes `json:"turns"`
		Barges     []barge     `json:"barges"`
		Reconnects []reconnect `json:"reconnects"`
	}{DurationS: r.Duration.Seconds(), CloseCode: r.CloseCode, EndReason: r.EndReason, Turns: r.Times()}
	for _, b := range r.Barges {
		x := barge{Turn: b.Turn, OnsetToDetectMS: ms(b.Detected.Sub(b.Onset)), StopMS: ms(b.Stopped.Sub(b.Detected)), PlayedMS: b.PlayedMS}
		if !b.Cancelled.IsZero() && !b.Sent.IsZero() {
			x.CancelMS = ms(b.Cancelled.Sub(b.Sent))
		}
		out.Barges = append(out.Barges, x)
	}
	for _, rc := range r.Reconnects {
		out.Reconnects = append(out.Reconnects, reconnect{MS: ms(rc.Ready.Sub(rc.Dropped)), Resumed: rc.Resumed})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
