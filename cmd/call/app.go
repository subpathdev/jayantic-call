package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/subpathdev/jayantic-call/internal/access"
	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/clock"
	"github.com/subpathdev/jayantic-call/internal/config"
	"github.com/subpathdev/jayantic-call/internal/devauth"
	"github.com/subpathdev/jayantic-call/internal/jwtauth"
	"github.com/subpathdev/jayantic-call/internal/mcpclient"
	"github.com/subpathdev/jayantic-call/internal/notestools"
	"github.com/subpathdev/jayantic-call/internal/obslog"
	"github.com/subpathdev/jayantic-call/internal/ollama"
	"github.com/subpathdev/jayantic-call/internal/prommetrics"
	"github.com/subpathdev/jayantic-call/internal/shoptools"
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
	metrics prommetrics.Registry
	log     *slog.Logger
	closers []io.Closer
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
	metrics := prommetrics.New(prommetrics.WithTools(append(shoptools.Names(), notestools.Names()...)...))
	tools, toolChat, closers, err := newTools(cfg, clk, llm, log)
	if err != nil {
		return nil, err
	}
	svc, err := call.NewService(cfg.Call, call.Deps{
		Transcriber: transcriber,
		Chat:        chat,
		Synthesizer: synth,
		Warmer:      warmer,
		Validator:   validator,
		Access:      access.NewAllowList(cfg.AllowSubjects),
		Tools:       tools,
		ToolChat:    toolChat,
		Clock:       clk,
		Observer:    obslog.New(log),
		Metrics:     metrics,
	})
	if err != nil {
		return nil, err
	}
	h, err := wsapi.NewHandler(svc, wsapi.Options{Log: log, Lead: cfg.PacingLead, OutRate: cfg.TTSRate})
	if err != nil {
		return nil, err
	}
	return &app{cfg: cfg, svc: svc, handler: h, metrics: metrics, log: log, closers: closers}, nil
}

// newTools builds the tool side: the catalogue, one MCP backend per configured endpoint, the
// allow-list and the model with tools. Without a configured endpoint or without any allow-list rule
// there are no tools (the call is chat only).
func newTools(cfg config.Config, clk call.Clock, llm upstream.Upstream, log *slog.Logger) (call.ToolRunner, call.ToolChat, []io.Closer, error) {
	rules := cfg.Tools.Allow
	if cfg.Tools.AllowFile != "" {
		b, err := os.ReadFile(cfg.Tools.AllowFile)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("CALL_TOOLS_ALLOW_FILE: %w", err)
		}
		more, err := config.ParseToolRules(string(b))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("CALL_TOOLS_ALLOW_FILE: %w", err)
		}
		rules = append(rules, more...)
	}
	backends := map[call.Endpoint]call.ToolBackend{}
	var closers []io.Closer
	// Both are reached as the person (ADR-0033, ADR-0034). Shopping takes the service's key and the
	// subject header instead if a key file is configured (ADR-0032).
	for _, e := range []struct {
		name, url string
		auth      func() (mcpclient.Auth, error)
	}{
		{shoptools.EndpointName, cfg.Tools.ShoppingURL, shoppingAuth(cfg.Tools.ShoppingKeyFile)},
		{notestools.EndpointName, cfg.Tools.NotesURL, callerToken},
	} {
		if e.url == "" {
			continue
		}
		auth, err := e.auth()
		if err != nil {
			return nil, nil, nil, err
		}
		b, err := mcpclient.New(mcpclient.Config{URL: e.url, Auth: auth}, clk)
		if err != nil {
			return nil, nil, nil, err
		}
		ep, err := call.ParseEndpoint(e.name)
		if err != nil {
			return nil, nil, nil, err
		}
		backends[ep] = b
		closers = append(closers, b)
	}
	if len(backends) == 0 || len(rules) == 0 {
		log.Info("tools are off", "endpoints", len(backends), "allow_rules", len(rules))
		return call.NoTools(), nil, closers, nil
	}
	tb, err := call.NewToolbox(call.ToolboxConfig{Catalogue: catalogue(), Backends: backends, Rules: rules})
	if err != nil {
		return nil, nil, nil, err
	}
	log.Info("tools are on", "endpoints", len(backends), "allow_rules", len(rules))
	return tb, ollama.NewToolChat(llm, cfg.ChatModel), closers, nil
}

func callerToken() (mcpclient.Auth, error) { return mcpclient.CallerToken(), nil }

// shoppingAuth sends the caller's own token, or, with a key file (read when the endpoint is used),
// the service's key and the caller's subject.
func shoppingAuth(keyFile string) func() (mcpclient.Auth, error) {
	return func() (mcpclient.Auth, error) {
		if keyFile == "" {
			return mcpclient.CallerToken(), nil
		}
		key, err := upstream.LoadKey(keyFile)
		if err != nil {
			return nil, err
		}
		return mcpclient.ServiceKey(key), nil
	}
}

// catalogue is every tool the service knows. An endpoint without a configured backend offers none.
func catalogue() []call.ToolDef {
	return append(shoptools.Catalogue(), notestools.Catalogue()...)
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

// admin is the handler of the admin port: metrics and health. The gateway never routes to it.
func (a *app) admin() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", a.metrics.Handler())
	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") }
	mux.HandleFunc("GET /healthz", ok)
	mux.HandleFunc("GET /readyz", ok)
	return mux
}

// serve runs the call server and the admin server until ctx is cancelled, then ends the calls and
// shuts down gracefully.
func (a *app) serve(ctx context.Context) error {
	lc := &net.ListenConfig{}
	ln, err := lc.Listen(ctx, "tcp", a.cfg.Addr)
	if err != nil {
		return err
	}
	adminLn, err := lc.Listen(ctx, "tcp", a.cfg.AdminAddr)
	if err != nil {
		_ = ln.Close()
		return err
	}
	return a.serveOn(ctx, ln, adminLn)
}

func (a *app) serveOn(ctx context.Context, ln, adminLn net.Listener) error {
	srv := &http.Server{
		Handler:           a.handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	adminSrv := &http.Server{Handler: a.admin(), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 2)
	go func() { errc <- srv.Serve(ln) }()
	go func() { errc <- adminSrv.Serve(adminLn) }()
	a.log.Info("listening", "addr", ln.Addr().String(), "admin", adminLn.Addr().String(), "version", version,
		"max_call", a.cfg.Call.MaxCall.String(), "resume_window", a.cfg.Call.ResumeWindow.String())

	select {
	case err := <-errc:
		_ = srv.Close()
		_ = adminSrv.Close()
		return err
	case <-ctx.Done():
	}
	a.log.Info("shutting down")
	defer func() {
		for _, c := range a.closers {
			_ = c.Close()
		}
	}()
	a.svc.Shutdown() // tells every client (bye, close 1001) so it can reconnect elsewhere
	sctx, cancel := context.WithTimeout(context.Background(), a.cfg.ShutdownGrace)
	defer cancel()
	err := srv.Shutdown(sctx)
	if werr := a.handler.Wait(sctx); werr != nil && err == nil {
		err = werr
	}
	if aerr := adminSrv.Shutdown(sctx); aerr != nil && err == nil {
		err = aerr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		a.log.Warn("some connections did not close in time")
		err = nil
	}
	return err
}
