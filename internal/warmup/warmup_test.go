package warmup_test

import (
	"context"
	"errors"
	"testing"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
	"github.com/subpathdev/jayantic-call/internal/warmup"
)

func TestWarmTouchesEveryBackend(t *testing.T) {
	stt, llm, tts := &calltest.STT{}, &calltest.LLM{Answer: "Hallo Welt"}, &calltest.TTS{}
	lang, _ := call.ParseLanguage("de")
	if err := warmup.New(stt, llm, tts).Warm(context.Background(), lang); err != nil {
		t.Fatal(err)
	}
	if stt.Calls.Load() != 1 || len(llm.Histories()) != 1 || tts.Calls.Load() != 1 {
		t.Errorf("stt %d, chat %d, tts %d", stt.Calls.Load(), len(llm.Histories()), tts.Calls.Load())
	}
	if llm.Closed.Load() != 1 {
		t.Error("the model stream must be closed after the first token")
	}
}

func TestWarmReportsFailures(t *testing.T) {
	boom := errors.New("boom")
	lang, _ := call.ParseLanguage("de")
	err := warmup.New(&calltest.STT{Err: boom}, &calltest.LLM{Answer: "x"}, &calltest.TTS{}).Warm(context.Background(), lang)
	if !errors.Is(err, boom) {
		t.Errorf("got %v", err)
	}
	err = warmup.New(&calltest.STT{}, &calltest.LLM{Err: boom}, &calltest.TTS{Err: boom}).Warm(context.Background(), lang)
	if !errors.Is(err, boom) {
		t.Errorf("got %v", err)
	}
}
