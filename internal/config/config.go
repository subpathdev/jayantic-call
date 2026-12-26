// Package config reads the service's settings from environment variables, so the binary runs the
// same in a container and on a laptop.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// DefaultPrompt is the system prompt of a call: German, short spoken sentences, a short first one.
const DefaultPrompt = "Du bist Jayantic, ein Sprachassistent am Telefon. Antworte auf Deutsch, außer der Nutzer spricht Englisch. " +
	"Sprich in kurzen, natürlichen Sätzen, ohne Markdown, ohne Listen, ohne Emojis und ohne Sonderzeichen. " +
	"Sprich Zahlen und Einheiten aus. Der erste Satz hat höchstens acht Wörter."

// Config is the validated settings: a plain struct (kept: Load enforces every rule).
type Config struct {
	Addr string
	// AdminAddr serves /metrics, /healthz and /readyz; it is never routed by the gateway.
	AdminAddr string
	LogLevel  slog.Level

	STTURL, TTSURL, LLMURL string
	// BackendKeyFile is optional: a file with the API key for the three backends.
	BackendKeyFile string
	STTModel       string
	ChatModel      string
	TTSRate        int

	AuthIssuer, AuthAudience, AuthJWKSURL string
	// DevKeyFile switches the development validator on; empty (the default) means off.
	DevKeyFile  string
	DevSubject  call.Subject
	DevTokenTTL time.Duration
	// AllowSubjects is the per-person allow-list; empty admits every valid token.
	AllowSubjects []call.Subject

	Call call.Settings
	// PacingLead is how far ahead of playback audio is sent to the client.
	PacingLead time.Duration
	// Warmup switches the warm-up of the backends at call start on (default) or off.
	Warmup bool
	// ShutdownGrace is how long a shutdown waits for connections to close.
	ShutdownGrace time.Duration
}

// Load reads the settings; getenv is os.Getenv in production.
func Load(getenv func(string) string) (Config, error) {
	var errs []error
	str := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}
	dur := func(key string, def time.Duration) time.Duration {
		v := getenv(key)
		if v == "" {
			return def
		}
		if v == "off" {
			return -1
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
			return def
		}
		return d
	}
	num := func(key string, def int) int {
		v := getenv(key)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
			return def
		}
		return n
	}

	c := Config{
		Addr:           str("CALL_ADDR", ":8080"),
		AdminAddr:      str("CALL_ADMIN_ADDR", ":9090"),
		BackendKeyFile: getenv("CALL_BACKEND_KEY_FILE"),
		STTModel:       str("CALL_STT_MODEL", "deepdml/faster-whisper-large-v3-turbo-ct2"),
		ChatModel:      str("CALL_CHAT_MODEL", "gemma4:12b-it-q4_K_M"),
		TTSRate:        num("CALL_TTS_RATE", 22050),
		AuthIssuer:     str("CALL_AUTH_ISSUER", "https://id.subpath.de"),
		AuthAudience:   str("CALL_AUTH_AUDIENCE", "https://mcp.subpath.de/voice"),
		DevKeyFile:     getenv("CALL_DEV_KEY_FILE"),
		DevTokenTTL:    dur("CALL_DEV_TOKEN_TTL", 10*time.Minute),
		PacingLead:     dur("CALL_PACING_LEAD", 400*time.Millisecond),
		ShutdownGrace:  dur("CALL_SHUTDOWN_GRACE", 10*time.Second),
		Warmup:         getenv("CALL_WARMUP") != "off",
	}
	base := getenv("CALL_BACKEND_URL")
	c.STTURL = str("CALL_STT_URL", base)
	c.TTSURL = str("CALL_TTS_URL", base)
	c.LLMURL = str("CALL_LLM_URL", base)
	for name, v := range map[string]string{"CALL_STT_URL": c.STTURL, "CALL_TTS_URL": c.TTSURL, "CALL_LLM_URL": c.LLMURL} {
		if v == "" {
			errs = append(errs, fmt.Errorf("%s (or CALL_BACKEND_URL) is required", name))
		} else if u, err := url.Parse(v); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("%s must be an http or https URL", name))
		}
	}
	c.AuthJWKSURL = str("CALL_AUTH_JWKS_URL", strings.TrimRight(c.AuthIssuer, "/")+"/.well-known/jwks.json")

	if err := c.LogLevel.UnmarshalText([]byte(str("CALL_LOG_LEVEL", "info"))); err != nil {
		errs = append(errs, fmt.Errorf("CALL_LOG_LEVEL: %w", err))
	}
	devSub, err := call.ParseSubject(str("CALL_DEV_SUBJECT", "dev"))
	if err != nil {
		errs = append(errs, fmt.Errorf("CALL_DEV_SUBJECT: %w", err))
	}
	c.DevSubject = devSub
	for _, s := range strings.Split(getenv("CALL_ALLOW_SUBJECTS"), ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		sub, err := call.ParseSubject(s)
		if err != nil {
			errs = append(errs, fmt.Errorf("CALL_ALLOW_SUBJECTS: %w", err))
			continue
		}
		c.AllowSubjects = append(c.AllowSubjects, sub)
	}

	c.Call = call.Settings{
		MaxCall:      dur("CALL_MAX_DURATION", 30*time.Minute),
		ResumeWindow: dur("CALL_RESUME_WINDOW", 60*time.Second),
		IdleCheck:    dur("CALL_IDLE_CHECK", 60*time.Second),
		IdleEnd:      dur("CALL_IDLE_END", 2*time.Minute),
		TokenWarn:    dur("CALL_TOKEN_WARN", 60*time.Second),
		TokenGrace:   dur("CALL_TOKEN_GRACE", 15*time.Second),
		MaxCalls:     num("CALL_MAX_CALLS", 8),
		SystemPrompt: str("CALL_SYSTEM_PROMPT", DefaultPrompt),
		MaxHistory:   num("CALL_MAX_HISTORY", 16),
		Chunker:      call.ChunkerOptions{MinWords: num("CALL_MIN_WORDS", 3)},
		Lookahead:    num("CALL_LOOKAHEAD", 2),
		InputRate:    16000,
		MaxUtterance: dur("CALL_MAX_UTTERANCE", 30*time.Second),
	}
	if c.Call.MaxCall <= 0 || c.Call.ResumeWindow <= 0 || c.PacingLead < 0 || c.TTSRate <= 0 {
		errs = append(errs, errors.New("durations and the TTS rate must be positive"))
	}
	if c.DevKeyFile != "" && c.DevTokenTTL <= 0 {
		errs = append(errs, errors.New("CALL_DEV_TOKEN_TTL must be positive"))
	}
	return c, errors.Join(errs...)
}
