package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/subpathdev/jayantic-call/internal/access"
	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/clock"
	"github.com/subpathdev/jayantic-call/internal/config"
	"github.com/subpathdev/jayantic-call/internal/devauth"
	"github.com/subpathdev/jayantic-call/internal/jwtauth"
	"github.com/subpathdev/jayantic-call/internal/obslog"
	"github.com/subpathdev/jayantic-call/internal/ollama"
	"github.com/subpathdev/jayantic-call/internal/speaches"
	"github.com/subpathdev/jayantic-call/internal/upstream"
	"github.com/subpathdev/jayantic-call/internal/warmup"
	"github.com/subpathdev/jayantic-call/internal/wsapi"
)

// app holds the wired-up parts. Each command is a method on it.
type app struct {
	cfg     config.Config
	svc     call.Service
	handler wsapi.Handler
	log     *slog.Logger
}

func run(ctx context.Context, getenv func(string) string, stderr io.Writer) error {
	a, err := newApp(getenv, stderr)
	if err != nil {
		return err
	}
	return a.serve(ctx)
}

func newApp(getenv func(string) string, stderr io.Writer) (*app, error) {
	cfg, err := config.Load(getenv)
	if err != nil {
		return nil, err
	}
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	clk := clock.System()

	var key upstream.Key
	if cfg.BackendKeyFile != "" {
		if key, err = upstream.LoadKey(cfg.BackendKeyFile); err != nil {
			return nil, err
		}
	}
	stt, err := upstream.New(cfg.STTURL, key)
	if err != nil {
		return nil, err
	}
	tts, err := upstream.New(cfg.TTSURL, key)
	if err != nil {
		return nil, err
	}
	llm, err := upstream.New(cfg.LLMURL, key)
	if err != nil {
		return nil, err
	}
	synth, err := speaches.NewSynthesizer(tts, cfg.TTSRate)
	if err != nil {
		return nil, err
	}

	validator, err := newValidator(cfg, clk, log)
	if err != nil {
		return nil, err
	}
	transcriber := speaches.NewTranscriber(stt, cfg.STTModel)
	chat := ollama.NewChat(llm, cfg.ChatModel)
	var warmer call.Warmer
	if cfg.Warmup {
		warmer = warmup.New(transcriber, chat, synth)
	}
	svc, err := call.NewService(cfg.Call, call.Deps{
		Transcriber: transcriber,
		Chat:        chat,
		Synthesizer: synth,
		Warmer:      warmer,
		Validator:   validator,
		Access:      access.NewAllowList(cfg.AllowSubjects),
		Tools:       call.NoTools(),
		Clock:       clk,
		Observer:    obslog.New(log),
	})
	if err != nil {
		return nil, err
	}
	h, err := wsapi.NewHandler(svc, wsapi.Options{Log: log, Lead: cfg.PacingLead, OutRate: cfg.TTSRate})
	if err != nil {
		return nil, err
	}
	return &app{cfg: cfg, svc: svc, handler: h, log: log}, nil
}

// newValidator builds the Pocket ID validator, and the development validator next to it only if a
// key file was given.
func newValidator(cfg config.Config, clk call.Clock, log *slog.Logger) (call.TokenValidator, error) {
	jwt, err := jwtauth.New(jwtauth.Config{Issuer: cfg.AuthIssuer, Audience: cfg.AuthAudience, JWKSURL: cfg.AuthJWKSURL}, clk)
	if err != nil {
		return nil, err
	}
	if cfg.DevKeyFile == "" {
		return jwt, nil
	}
	key, err := upstream.LoadKey(cfg.DevKeyFile)
	if err != nil {
		return nil, err
	}
	dev, err := devauth.New(key, cfg.DevSubject, cfg.DevTokenTTL, clk)
	if err != nil {
		return nil, err
	}
	log.Warn("development validator is ON: the API key in CALL_DEV_KEY_FILE is accepted as a token", "subject", cfg.DevSubject.String())
	return firstOf{dev, jwt}, nil
}

// firstOf accepts a token if any validator does; it returns the last validator's error.
type firstOf []call.TokenValidator

func (f firstOf) Validate(ctx context.Context, t call.Token) (call.Identity, error) {
	var err error
	for _, v := range f {
		var id call.Identity
		if id, err = v.Validate(ctx, t); err == nil {
			return id, nil
		}
	}
	return nil, err
}

// serve runs the HTTP server until ctx is cancelled, then ends the calls and shuts down gracefully.
func (a *app) serve(ctx context.Context) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", a.cfg.Addr)
	if err != nil {
		return err
	}
	return a.serveOn(ctx, ln)
}

func (a *app) serveOn(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           a.handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	a.log.Info("listening", "addr", ln.Addr().String(), "version", version,
		"max_call", a.cfg.Call.MaxCall.String(), "resume_window", a.cfg.Call.ResumeWindow.String())

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	a.log.Info("shutting down")
	a.svc.Shutdown() // tells every client (bye, close 1001) so it can reconnect elsewhere
	sctx, cancel := context.WithTimeout(context.Background(), a.cfg.ShutdownGrace)
	defer cancel()
	err := srv.Shutdown(sctx)
	if werr := a.handler.Wait(sctx); werr != nil && err == nil {
		err = werr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		a.log.Warn("some connections did not close in time")
		err = nil
	}
	return err
}
