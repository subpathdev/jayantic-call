package vad

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

const frameSamples = 320

func tone(amp float64) []byte {
	b := make([]byte, frameSamples*2)
	for i := 0; i < frameSamples; i++ {
		v := int16(amp * 32767 * math.Sin(2*math.Pi*220*float64(i)/16000))
		binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
	}
	return b
}

// feed sends n frames of amplitude amp and returns the non-None events with the frame index.
type fed struct {
	ev Event
	at int
}

func run(ep Endpointer, script []struct {
	amp float64
	ms  int
}) []fed {
	var out []fed
	t0 := time.Unix(1000, 0)
	i := 0
	for _, seg := range script {
		for n := 0; n < seg.ms/20; n++ {
			i++
			ev := ep.Feed(tone(seg.amp), t0.Add(time.Duration(i)*20*time.Millisecond))
			if ev.Kind != None {
				out = append(out, fed{ev, i})
			}
		}
	}
	return out
}

type seg = struct {
	amp float64
	ms  int
}

func TestEndpointer(t *testing.T) {
	tests := []struct {
		name   string
		script []seg
		want   []Kind
		// atFrame is the frame index (1-based) of the last event
		endAt int
	}{
		{"silence only", []seg{{0.0005, 2000}}, nil, 0},
		{"one utterance", []seg{{0.0005, 500}, {0.3, 1000}, {0.0005, 1000}}, []Kind{Start, End}, 25 + 50 + 25},
		{"click is dropped", []seg{{0.0005, 500}, {0.3, 120}, {0.0005, 1000}}, []Kind{Start, Dropped}, 0},
		{"pause shorter than hangover continues", []seg{{0.0005, 500}, {0.3, 500}, {0.0005, 300}, {0.3, 500}, {0.0005, 1000}}, []Kind{Start, End}, 0},
		{"pause longer than hangover splits", []seg{{0.0005, 500}, {0.3, 500}, {0.0005, 700}, {0.3, 500}, {0.0005, 1000}}, []Kind{Start, End, Start, End}, 0},
		{"too short onset ignored", []seg{{0.0005, 500}, {0.3, 60}, {0.0005, 500}}, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := run(New(Default()), tt.script)
			var kinds []Kind
			for _, f := range got {
				kinds = append(kinds, f.ev.Kind)
			}
			if len(kinds) != len(tt.want) {
				t.Fatalf("events %v, want %v", kinds, tt.want)
			}
			for i := range kinds {
				if kinds[i] != tt.want[i] {
					t.Fatalf("events %v, want %v", kinds, tt.want)
				}
			}
			if tt.endAt > 0 && got[len(got)-1].at != tt.endAt {
				t.Errorf("end at frame %d, want %d", got[len(got)-1].at, tt.endAt)
			}
		})
	}
}

func TestEndpointerKeepsPreRollAndReportsTimes(t *testing.T) {
	got := run(New(Default()), []seg{{0.0005, 500}, {0.3, 1000}, {0.0005, 1000}})
	end := got[1].ev
	t0 := time.Unix(1000, 0)
	// voice began after 500 ms of silence: frame 26 ends at 520 ms, so it starts at 500 ms
	if d := end.Onset.Sub(t0); d != 500*time.Millisecond {
		t.Errorf("onset at %v, want 500ms", d)
	}
	if d := end.VoiceEnd.Sub(t0); d != 1500*time.Millisecond {
		t.Errorf("voice end at %v, want 1500ms", d)
	}
	// pre-roll 300 ms + 1000 ms voice + 500 ms hangover
	if want := 1800 * 16000 / 1000 * 2; len(end.PCM) != want {
		t.Errorf("pcm = %d bytes, want %d", len(end.PCM), want)
	}
}

func TestSetOnsetAndFlush(t *testing.T) {
	ep := New(Default())
	ep.SetOnset(300 * time.Millisecond)
	got := run(ep, []seg{{0.0005, 500}, {0.3, 200}, {0.0005, 100}})
	if len(got) != 0 {
		t.Fatalf("200 ms of voice started with onset 300 ms: %v", got)
	}
	ep = New(Default())
	run(ep, []seg{{0.0005, 500}, {0.3, 600}})
	if ev := ep.Flush(time.Now()); ev.Kind != End {
		t.Errorf("flush gave %v, want End", ev.Kind)
	}
	if ev := ep.Flush(time.Now()); ev.Kind != None {
		t.Errorf("second flush gave %v", ev.Kind)
	}
}
