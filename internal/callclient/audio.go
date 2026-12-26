package callclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/subpathdev/jayantic-call/internal/wav"
)

// MicRate is the microphone sample rate of the protocol.
const MicRate = 16000

// FrameDuration is the length of every microphone frame.
const FrameDuration = 20 * time.Millisecond

// FrameBytes is the size of one 20 ms s16le frame.
const FrameBytes = MicRate * 2 * int(FrameDuration/time.Millisecond) / 1000

// Frame is 20 ms of microphone audio and the time it was captured (its end).
type Frame struct {
	Data []byte
	At   time.Time
}

// Source delivers microphone frames until the input ends or Close is called.
type Source interface {
	// Frames is closed at the end of the input.
	Frames() <-chan Frame
	Close()
}

// NewWAVSequence feeds recorded 16 kHz mono WAV files as the microphone, in real time. After each
// file it feeds silence until idle returns (the assistant has answered), then waits pause before
// the next file. After the last file it feeds silence until idle returns and for tail more. With a
// nil idle the files are fed back to back followed by tail of silence.
func NewWAVSequence(paths []string, pause, tail time.Duration, idle func(context.Context) error) (Source, error) {
	var clips [][]byte
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		rate, pcm, err := wav.Decode(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		if rate != MicRate {
			return nil, fmt.Errorf("%s: sample rate %d, need %d (ffmpeg -i in -ar 16000 -ac 1 -sample_fmt s16 out.wav)", p, rate, MicRate)
		}
		clips = append(clips, pcm)
	}
	if len(clips) == 0 {
		return nil, errors.New("no WAV file given")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &wavSource{frames: make(chan Frame, 512), cancel: cancel}
	go s.run(ctx, clips, pause, tail, idle)
	return s, nil
}

type wavSource struct {
	frames chan Frame
	cancel context.CancelFunc
}

func (s *wavSource) Frames() <-chan Frame { return s.frames }
func (s *wavSource) Close()               { s.cancel() }

func (s *wavSource) run(ctx context.Context, clips [][]byte, pause, tail time.Duration, idle func(context.Context) error) {
	defer close(s.frames)
	next := time.Now()
	emit := func(data []byte) bool {
		next = next.Add(FrameDuration)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Until(next)):
		}
		select {
		case s.frames <- Frame{Data: data, At: time.Now()}:
			return true
		case <-ctx.Done():
			return false
		}
	}
	silence := make([]byte, FrameBytes)
	silent := func(d time.Duration) bool {
		for range int(d / FrameDuration) {
			if !emit(silence) {
				return false
			}
		}
		return true
	}
	untilIdle := func() bool {
		if idle == nil {
			return true
		}
		done := make(chan struct{})
		go func() { _ = idle(ctx); close(done) }()
		for {
			select {
			case <-done:
				return true
			default:
				if !emit(silence) {
					return false
				}
			}
		}
	}
	for i, pcm := range clips {
		for off := 0; off+FrameBytes <= len(pcm); off += FrameBytes {
			if !emit(pcm[off : off+FrameBytes]) {
				return
			}
		}
		if idle != nil {
			if !silent(300*time.Millisecond) || !untilIdle() || (i < len(clips)-1 && !silent(pause)) {
				return
			}
		}
	}
	silent(tail)
}

// NewMicSource records the default input with parec (PulseAudio or PipeWire's pulse layer).
func NewMicSource() (Source, error) {
	path, err := exec.LookPath("parec")
	if err != nil {
		return nil, errors.New("parec not found (install pulseaudio-utils or the PipeWire pulse tools)")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, path, "--format=s16le", "--rate="+strconv.Itoa(MicRate), "--channels=1", "--latency-msec=20")
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	s := &micSource{frames: make(chan Frame, 512), cancel: cancel}
	go func() {
		defer close(s.frames)
		defer func() { _ = cmd.Wait() }()
		for {
			buf := make([]byte, FrameBytes)
			if _, err := io.ReadFull(out, buf); err != nil {
				return
			}
			select {
			case s.frames <- Frame{Data: buf, At: time.Now()}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return s, nil
}

type micSource struct {
	frames chan Frame
	cancel context.CancelFunc
}

func (s *micSource) Frames() <-chan Frame { return s.frames }
func (s *micSource) Close()               { s.cancel() }

// Speaker plays what the service sends. Played tells how much of a turn was played, from the
// moment it started (a virtual clock: frames arrive paced, so the clock follows playback).
type Speaker interface {
	// Write adds s16le PCM of a turn.
	Write(turn uint32, rate int, pcm []byte) error
	// Played is the audio of the turn played so far.
	Played(turn uint32) time.Duration
	// Playing reports whether queued audio is still playing.
	Playing() bool
	// Stop flushes everything at once and returns how much of the turn was played.
	Stop(turn uint32) time.Duration
	Close() error
}

// NewVirtualSpeaker "plays" in real time without a sound device.
func NewVirtualSpeaker() Speaker { return &speaker{} }

// NewPulseSpeaker plays through paplay; Stop kills the process, which flushes its buffer.
func NewPulseSpeaker() (Speaker, error) {
	path, err := exec.LookPath("paplay")
	if err != nil {
		return nil, errors.New("paplay not found")
	}
	return &speaker{paplay: path}, nil
}

type speaker struct {
	paplay string

	mu       sync.Mutex
	turn     uint32
	origin   time.Time
	playhead time.Time
	silent   time.Duration
	total    time.Duration

	cmd  *exec.Cmd
	in   io.WriteCloser
	rate int
}

const outputLatency = 40 * time.Millisecond // paplay --latency-msec

func (s *speaker) Write(turn uint32, rate int, pcm []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if turn != s.turn || s.playhead.IsZero() {
		s.turn, s.origin, s.playhead, s.silent, s.total = turn, now, now, 0, 0
	}
	if s.playhead.Before(now) {
		s.silent += now.Sub(s.playhead)
		s.playhead = now
	}
	dur := time.Duration(len(pcm)/2) * time.Second / time.Duration(rate)
	s.playhead = s.playhead.Add(dur)
	s.total += dur
	if s.paplay == "" {
		return nil
	}
	if s.cmd == nil || s.rate != rate {
		s.killLocked()
		cmd := exec.CommandContext(context.Background(), s.paplay, "--raw", "--format=s16le", "--channels=1", "--rate="+strconv.Itoa(rate), "--latency-msec=40")
		in, err := cmd.StdinPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		s.cmd, s.in, s.rate = cmd, in, rate
	}
	_, err := s.in.Write(pcm)
	return err
}

func (s *speaker) playedLocked(turn uint32) time.Duration {
	if turn != s.turn {
		return 0
	}
	p := time.Since(s.origin) - s.silent
	if s.paplay != "" {
		p -= outputLatency
	}
	return max(0, min(s.total, p))
}

func (s *speaker) Played(turn uint32) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.playedLocked(turn)
}

func (s *speaker) Playing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Now().Before(s.playhead)
}

func (s *speaker) Stop(turn uint32) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.playedLocked(turn)
	s.playhead = time.Time{}
	s.killLocked()
	return p
}

func (s *speaker) killLocked() {
	if s.cmd == nil {
		return
	}
	_ = s.cmd.Process.Kill()
	go func(c *exec.Cmd) { _ = c.Wait() }(s.cmd)
	s.cmd, s.in = nil, nil
}

func (s *speaker) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.killLocked()
	return nil
}
