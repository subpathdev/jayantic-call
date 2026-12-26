// Package warmup implements the call domain's Warmer port: it touches speech-to-text, the model and
// text-to-speech once when a call starts, so that the first question meets loaded models and open
// connections (the prototype measured 1.2 s warm against 2 s and more for a first turn).
package warmup

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// New returns a Warmer that uses the same adapters as the calls.
func New(stt call.Transcriber, chat call.Chat, tts call.Synthesizer) call.Warmer {
	return &warmer{stt: stt, chat: chat, tts: tts}
}

type warmer struct {
	stt  call.Transcriber
	chat call.Chat
	tts  call.Synthesizer
}

// Warm runs the three requests in parallel and returns the first error.
func (w *warmer) Warm(ctx context.Context, lang call.Language) error {
	var wg sync.WaitGroup
	errs := make([]error, 3)
	run := func(i int, f func() error) {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = f() }()
	}
	run(0, func() error {
		silence, err := call.NewPCM(16000, make([]byte, 16000*2/2)) // 0.5 s
		if err != nil {
			return err
		}
		_, err = w.stt.Transcribe(ctx, silence, lang)
		return err
	})
	run(1, func() error {
		s, err := w.chat.Stream(ctx, []call.Message{{Role: call.RoleUser, Text: "Hallo"}})
		if err != nil {
			return err
		}
		defer s.Close() // closing the stream stops the generation after the first token
		if _, err := s.Next(); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		return nil
	})
	run(2, func() error {
		_, err := w.tts.Synthesize(ctx, "Hallo.", lang, call.Voice{})
		return err
	})
	wg.Wait()
	return errors.Join(errs...)
}
