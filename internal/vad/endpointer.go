// Package vad finds the start and end of speech in a stream of microphone frames with an
// energy threshold that follows the noise floor. It is a stand-in for the Android endpointer
// (design note section 2); a neural VAD such as Silero would replace it in the real service.
package vad

import (
	"encoding/binary"
	"math"
	"time"
)

// Kind says what a frame changed.
type Kind uint8

// What Feed can report.
const (
	None    Kind = iota
	Start        // speech began (after the onset debounce)
	End          // the utterance is over
	Dropped      // speech was too short to count
)

// Event is the result of one frame.
type Event struct {
	Kind     Kind
	Onset    time.Time // Start, End, Dropped: when the voice began
	VoiceEnd time.Time // End: end of the last voiced frame
	PCM      []byte    // End: the utterance with pre-roll, without the trailing hangover
}

// Config tunes the endpointer. A plain settings struct (kept: no rule beyond the defaults).
type Config struct {
	Rate     int           // sample rate in Hz
	Frame    time.Duration // length of every frame
	Onset    time.Duration // voiced time before Start while idle
	Hangover time.Duration // silence that ends an utterance
	MinVoice time.Duration // shorter voiced time is Dropped
	PreRoll  time.Duration // audio kept before the onset
	MaxUtter time.Duration // an utterance is ended after this
	// MarginDB is how far above the noise floor a frame must be; FloorDB is the lowest threshold.
	MarginDB float64
	FloorDB  float64
}

// Default is the configuration the prototype starts with.
func Default() Config {
	return Config{
		Rate: 16000, Frame: 20 * time.Millisecond,
		Onset: 100 * time.Millisecond, Hangover: 500 * time.Millisecond, MinVoice: 250 * time.Millisecond,
		PreRoll: 300 * time.Millisecond, MaxUtter: 30 * time.Second,
		MarginDB: 12, FloorDB: -48,
	}
}

// Endpointer consumes frames in order.
type Endpointer interface {
	// Feed takes one frame (s16le, Config.Frame long) that ended at the given time.
	Feed(frame []byte, at time.Time) Event
	// SetOnset changes the voiced time needed to start, e.g. longer while the assistant speaks.
	SetOnset(d time.Duration)
	// Flush ends a running utterance at the end of the input.
	Flush(at time.Time) Event
}

// New returns an Endpointer.
func New(cfg Config) Endpointer {
	return &endpointer{cfg: cfg, floor: -70}
}

type endpointer struct {
	cfg   Config
	floor float64 // noise floor in dBFS

	frames   [][]byte // pre-roll ring while idle
	inSpeech bool     // true once Start was reported
	voiced   int      // voiced frames so far in this candidate/utterance
	run      int      // consecutive voiced frames while idle
	quiet    int      // consecutive quiet frames while in speech
	buf      []byte   // utterance audio
	pending  [][]byte // frames of the onset run (not yet Start)
	onsetAt  time.Time
	lastVoic time.Time
	started  time.Time
}

func (e *endpointer) SetOnset(d time.Duration) { e.cfg.Onset = d }

func levelDB(frame []byte) float64 {
	n := len(frame) / 2
	if n == 0 {
		return -100
	}
	var sum float64
	for i := 0; i < n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(frame[2*i:]))) / 32768
		sum += v * v
	}
	rms := math.Sqrt(sum / float64(n))
	if rms < 1e-5 {
		return -100
	}
	return 20 * math.Log10(rms)
}

func (e *endpointer) count(d time.Duration) int {
	n := int(d / e.cfg.Frame)
	if n < 1 {
		n = 1
	}
	return n
}

func (e *endpointer) Feed(frame []byte, at time.Time) Event {
	level := levelDB(frame)
	threshold := math.Max(e.floor+e.cfg.MarginDB, e.cfg.FloorDB)
	voiced := level > threshold

	if !voiced { // follow the floor on quiet frames: quickly down, slowly up
		if level < e.floor {
			e.floor = level
		} else {
			e.floor += (level - e.floor) * 0.02
		}
	}

	if !e.inSpeech {
		return e.idle(frame, at, voiced)
	}
	return e.speaking(frame, at, voiced)
}

func (e *endpointer) idle(frame []byte, at time.Time, voiced bool) Event {
	if !voiced {
		e.run = 0
		e.pending = nil
		e.pushPreRoll(frame)
		return Event{}
	}
	if e.run == 0 {
		e.onsetAt = at.Add(-e.cfg.Frame)
	}
	e.run++
	e.pending = append(e.pending, frame)
	if e.run < e.count(e.cfg.Onset) {
		return Event{}
	}
	e.inSpeech = true
	e.voiced = e.run
	e.quiet = 0
	e.lastVoic = at
	e.started = e.onsetAt
	e.buf = e.buf[:0]
	for _, f := range e.frames {
		e.buf = append(e.buf, f...)
	}
	for _, f := range e.pending {
		e.buf = append(e.buf, f...)
	}
	e.frames, e.pending, e.run = nil, nil, 0
	return Event{Kind: Start, Onset: e.onsetAt}
}

func (e *endpointer) pushPreRoll(frame []byte) {
	e.frames = append(e.frames, frame)
	if max := e.count(e.cfg.PreRoll); len(e.frames) > max {
		e.frames = e.frames[len(e.frames)-max:]
	}
}

func (e *endpointer) speaking(frame []byte, at time.Time, voiced bool) Event {
	e.buf = append(e.buf, frame...)
	if voiced {
		e.voiced++
		e.quiet = 0
		e.lastVoic = at
	} else {
		e.quiet++
	}
	if e.quiet >= e.count(e.cfg.Hangover) || time.Duration(len(e.buf)/2)*time.Second/time.Duration(e.cfg.Rate) >= e.cfg.MaxUtter {
		return e.finish()
	}
	return Event{}
}

func (e *endpointer) finish() Event {
	ev := Event{Onset: e.started, VoiceEnd: e.lastVoic}
	voicedFor := time.Duration(e.voiced) * e.cfg.Frame
	if voicedFor < e.cfg.MinVoice {
		ev.Kind = Dropped
	} else {
		ev.Kind = End
		ev.PCM = append([]byte(nil), e.buf...)
	}
	e.inSpeech = false
	e.buf = e.buf[:0]
	e.quiet, e.voiced, e.run = 0, 0, 0
	return ev
}

func (e *endpointer) Flush(at time.Time) Event {
	if !e.inSpeech {
		return Event{}
	}
	return e.finish()
}
