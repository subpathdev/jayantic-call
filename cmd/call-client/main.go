// Command call-client is a small test client of the call service: it speaks the WebSocket protocol
// (docs/protocol.md) with the microphone (parec) and speaker (paplay), or headless with recorded
// WAV files, and prints the latencies of every turn. Wear a headset: there is no echo
// cancellation.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/callclient"
	"github.com/subpathdev/jayantic-call/internal/upstream"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type flags struct {
	url, keyFile, wavs, jsonOut, lang, voice string
	mic, play, hideText                      bool
	hangover, onset, bargeOnset, pause, tail time.Duration
	dropAfter, maxWait                       time.Duration
}

// app holds the parts; the command is its method.
type app struct {
	cl  callclient.Client
	src callclient.Source
	out io.Writer
	f   flags
}

func run(ctx context.Context, args []string, out io.Writer) error {
	var f flags
	fs := flag.NewFlagSet("call-client", flag.ContinueOnError)
	fs.StringVar(&f.url, "url", "ws://localhost:8080/v1/call", "call service WebSocket URL")
	fs.StringVar(&f.keyFile, "key-file", os.ExpandEnv("$HOME/.config/agentgateway/jayantic-android.key"), "file with the bearer token (the dev API key); read at run time, never printed")
	fs.StringVar(&f.wavs, "wav", "", "comma-separated 16 kHz mono WAV files fed as the microphone (headless); with several files each waits for the answer")
	fs.BoolVar(&f.mic, "mic", false, "use the microphone (parec) and the speaker (paplay)")
	fs.BoolVar(&f.play, "play", false, "with --wav: also play the answer on the speaker")
	fs.StringVar(&f.jsonOut, "json", "", "write the numbers as JSON to this file")
	fs.StringVar(&f.lang, "lang", "de", "call language")
	fs.StringVar(&f.voice, "voice", "", "TTS voice (default: the service's choice)")
	fs.BoolVar(&f.hideText, "hide-text", false, "print character counts instead of transcripts and answers")
	fs.DurationVar(&f.hangover, "hangover", 500*time.Millisecond, "silence that ends an utterance")
	fs.DurationVar(&f.onset, "onset", 100*time.Millisecond, "voiced time that starts an utterance")
	fs.DurationVar(&f.bargeOnset, "barge-onset", 250*time.Millisecond, "voiced time that interrupts the assistant")
	fs.DurationVar(&f.pause, "pause", 1500*time.Millisecond, "with several --wav files: silence after an answer before the next question")
	fs.DurationVar(&f.tail, "tail", 3*time.Second, "silence after the last file")
	fs.DurationVar(&f.dropAfter, "drop-after-audio", 0, "close the socket this long after the first audio frame (reconnect test)")
	fs.DurationVar(&f.maxWait, "max-wait", 5*time.Minute, "give up after this long")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (f.wavs == "") == !f.mic {
		return errors.New("give exactly one of --wav or --mic")
	}
	a, err := newApp(f, out)
	if err != nil {
		return err
	}
	return a.run(ctx)
}

func newApp(f flags, out io.Writer) (*app, error) {
	key, err := upstream.LoadKey(f.keyFile)
	if err != nil {
		return nil, err
	}
	token, err := call.ParseToken(key.Reveal())
	if err != nil {
		return nil, err
	}
	var speaker callclient.Speaker
	if f.mic || f.play {
		if speaker, err = callclient.NewPulseSpeaker(); err != nil {
			return nil, err
		}
	} else {
		speaker = callclient.NewVirtualSpeaker()
	}
	cl, err := callclient.New(callclient.Options{
		URL: f.url, Token: token, Lang: f.lang, Voice: f.voice, Speaker: speaker, Log: out, ShowText: !f.hideText,
		Hangover: f.hangover, Onset: f.onset, BargeOnset: f.bargeOnset, DropAfterAudio: f.dropAfter,
	})
	if err != nil {
		return nil, err
	}
	var src callclient.Source
	if f.mic {
		src, err = callclient.NewMicSource()
	} else {
		paths := strings.Split(f.wavs, ",")
		var idle func(context.Context) error
		if len(paths) > 1 {
			idle = cl.WaitIdle
		}
		src, err = callclient.NewWAVSequence(paths, f.pause, f.tail, idle)
	}
	if err != nil {
		return nil, err
	}
	return &app{cl: cl, src: src, out: out, f: f}, nil
}

func (a *app) run(ctx context.Context) error {
	defer a.src.Close()
	ctx, cancel := context.WithTimeout(ctx, a.f.maxWait)
	defer cancel()
	fmt.Fprintf(a.out, "call to %s (hangover %s, onset %s, barge-in onset %s)\n", a.f.url, a.f.hangover, a.f.onset, a.f.bargeOnset)
	res, err := a.cl.Run(ctx, a.src)
	if err != nil {
		return err
	}
	res.Summary(a.out)
	if a.f.jsonOut != "" {
		jf, err := os.Create(a.f.jsonOut)
		if err != nil {
			return err
		}
		defer jf.Close()
		return res.WriteJSON(jf)
	}
	return nil
}
