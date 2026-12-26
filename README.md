# jayantic-call

The call service of the Jayantic voice assistant: **one WebSocket per call** (JSON control messages plus binary 16 kHz PCM frames), a streaming pipeline with barge-in, and the existing backends on the GPU box `llm` (Whisper and Piper through speaches and voice-router, Ollama `gemma4`). Design: the vault note *Jayantic Real Call Mode*; login: ADR-0030; tool calls (not in v1): ADR-0032. The wire protocol is in [docs/protocol.md](docs/protocol.md).

```
client mic ─▶ client VAD ─▶ WebSocket ─▶ utterance buffer ─▶ Whisper ─▶ text ─▶ history + prompt
     ▲                                                                              │
     │ interrupt{played_ms}: cancel STT/model/TTS,                                  ▼
     │ keep only what was heard                          Piper ◀─ sentence chunker ◀─ Ollama stream
 playback ◀─ paced binary frames (≤ 400 ms ahead) ◀──────── sentence queue ◀──────────┘
```

Status: first version (v1). No tools yet (the `ToolRunner` port exists), no recording, no metrics endpoint, no Dockerfile or manifests (a separate step).

## Run

```bash
go build -o bin/call ./cmd/call
CALL_BACKEND_URL=https://ollama.home.subpath.de \
CALL_BACKEND_KEY_FILE=~/.config/agentgateway/jayantic-android.key \
CALL_DEV_KEY_FILE=~/.config/agentgateway/jayantic-android.key \
CALL_ADDR=127.0.0.1:8080 ./bin/call
```

All settings are environment variables (container friendly); the process shuts down gracefully on SIGTERM (it tells every client with `bye` and close `1001`, then drains). The call port serves only the WebSocket; `GET /metrics` (Prometheus text format), `GET /healthz` and `GET /readyz` are on a separate admin port (`CALL_ADMIN_ADDR`) that the gateway route never reaches. The metrics are listed in [docs/metrics.md](docs/metrics.md). Image, Helm chart and Grafana dashboard: [docs/deploy.md](docs/deploy.md).

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `CALL_ADDR` | `:8080` | listen address of the call port (WebSocket only) |
| `CALL_ADMIN_ADDR` | `:9090` | listen address of the admin port: `/metrics`, `/healthz`, `/readyz`; keep it off the gateway |
| `CALL_BACKEND_URL` | required | base URL of the backends; `CALL_STT_URL`, `CALL_TTS_URL`, `CALL_LLM_URL` override one each (in the cluster: the speaches waker, voice-router, the Ollama waker) |
| `CALL_BACKEND_KEY_FILE` | none | file with the backends' API key (read at start, never logged) |
| `CALL_STT_MODEL` / `CALL_CHAT_MODEL` | `deepdml/faster-whisper-large-v3-turbo-ct2` / `gemma4:12b-it-q4_K_M` | models |
| `CALL_TTS_RATE` | `22050` | sample rate of voice-router's raw PCM |
| `CALL_AUTH_ISSUER` / `CALL_AUTH_AUDIENCE` / `CALL_AUTH_JWKS_URL` | `https://id.subpath.de` / `https://mcp.subpath.de/voice` / issuer + `/.well-known/jwks.json` | Pocket ID token validation (ADR-0030) |
| `CALL_ALLOW_SUBJECTS` | empty = every valid token | comma list: per-person allow-list (second lock behind the Pocket ID group `voice`) |
| `CALL_DEV_KEY_FILE` | **off** | switches the development validator on: the API key in this file is accepted as a bearer token for subject `CALL_DEV_SUBJECT` (default `dev`), expiring `CALL_DEV_TOKEN_TTL` (default 10 m) after each use. Logs a warning at start. Never set it in production |
| `CALL_MAX_DURATION` | `30m` | maximum call duration (the gateway checks the token at the upgrade only) |
| `CALL_RESUME_WINDOW` | `60s` | how long a dropped call is kept |
| `CALL_IDLE_CHECK` / `CALL_IDLE_END` | `60s` / `2m` | "still there?" and end after silence (`off` disables) |
| `CALL_TOKEN_WARN` / `CALL_TOKEN_GRACE` | `60s` / `15s` | `token.expiring` lead and grace after expiry |
| `CALL_MAX_CALLS` | `8` | calls held at once |
| `CALL_MAX_HISTORY`, `CALL_MIN_WORDS`, `CALL_LOOKAHEAD`, `CALL_MAX_UTTERANCE` | `16`, `3`, `2`, `30s` | history messages, sentences under N words merge forward, sentences synthesised ahead, longest utterance |
| `CALL_PACING_LEAD` | `400ms` | how far ahead of playback audio is sent |
| `CALL_SYSTEM_PROMPT` | German speech prompt | system prompt |
| `CALL_WARMUP` | on (`off` disables) | when a new call starts, touch Whisper, the model and Piper once in the background so the first question meets loaded models and open connections (it also wakes `llm`) |
| `CALL_LOG_LEVEL`, `CALL_SHUTDOWN_GRACE` | `info`, `10s` | |

Logs are JSON lines with the call ID and the person's `sub`: call start and end, interrupts, per-turn stage latencies (`first audio` line), errors. They never carry audio, transcripts or answers, and never a token.

## Test client

`cmd/call-client` speaks the protocol with the endpointer of the prototype, a speaker and the latency report; headless with WAV files, or with the microphone (`parec`) and speaker (`paplay`). **Wear a headset**: there is no echo cancellation.

```bash
go build -o bin/call-client ./cmd/call-client
scripts/make-test-wavs.sh /tmp/wavs                       # synthetic questions through the speech endpoint

# one question, headless; the key file is the bearer token (dev validator), read at run time
bin/call-client --url ws://127.0.0.1:8080/v1/call --wav /tmp/wavs/q01.wav
# a conversation: each question waits for the answer
bin/call-client --wav /tmp/wavs/q02.wav,/tmp/wavs/q03.wav,/tmp/wavs/q04.wav
# reconnect: cut the socket 1.5 s after the first audio, then resume
bin/call-client --wav /tmp/wavs/q02.wav,/tmp/wavs/q03.wav --drop-after-audio 1500ms
# live
bin/call-client --mic
```

It prints a live timeline and per turn the time from the user's last voiced frame to the service's first audio frame; barge-in numbers (voice onset to detected, detected to playback stopped, interrupt to `turn.cancelled`) and reconnect times; `--json file` writes the numbers. A single `--wav` file is fed continuously (a barge-in file: a long question, 4 s of silence, the interruption).

## Code layout

| Package | Role |
| :--- | :--- |
| `internal/call` | **Domain.** Opaque values (`CallID`, `Subject`, `Language`, `Voice`, `TurnID`, `Token` (redacted), `PCM`), enums (`State`, `Role`, `EndReason`), the ports (`Transcriber`, `Chat`/`TokenStream`, `Synthesizer`, `TokenValidator`, `Access`, `Warmer`, `ToolRunner`, `Output`, `Observer`, `Metrics`, `Clock`), the per-call `Session` (state machine, turn pipeline, barge-in, history truncation to what was heard, sentence `Chunker`) and the `Service`/`Call` use cases (open, resume, maximum duration, token renewal, idle handling, one call per person). Knows nothing about HTTP, WebSocket, Ollama or files. |
| `internal/wsapi` | **Transport.** The wire types (`messages.go`), the binary frame codec, the paced `output` (implements `call.Output` for one connection) and the HTTP/WebSocket `Handler`. Depends only on `call.Service`. |
| `internal/speaches` | Adapter: `Transcriber` (`/v1/audio/transcriptions`) and `Synthesizer` (`/v1/audio/speech` through voice-router, raw PCM). |
| `internal/ollama` | Adapter: `Chat` over `/v1/chat/completions` server-sent events, `reasoning_effort: none`. |
| `internal/jwtauth` | Adapter: `TokenValidator` for Pocket ID JWTs (JWKS cached, rotation followed, throttled refresh). |
| `internal/devauth` | Adapter: development `TokenValidator` (one API key), off by default. |
| `internal/access` | Adapter: `Access` allow-list. |
| `internal/prommetrics` | Adapter: the domain's `Metrics` port as Prometheus metrics (`jayantic_call_*`) plus the Go and process collectors, served at `/metrics`. |
| `internal/warmup` | Adapter: `Warmer` (one tiny request to each backend at call start). |
| `internal/speaches`, `internal/upstream` | Adapters: STT/TTS over HTTP. A transient upstream failure (502/503/504 or a transport error, never a cancel) is retried once after 100 ms; synthesis runs at most a few sentences ahead of playback. |
| `internal/obslog` | Adapter: `Observer` as slog lines (call ID, subject, latencies; no content). |
| `internal/upstream` | Backend HTTP client with the optional API key (`Key`, redacted). |
| `internal/clock`, `internal/wav` | System clock; WAV helpers. |
| `internal/config` | Environment to validated settings. |
| `internal/callclient`, `internal/vad` | The test client's logic (protocol client, sources, speaker, report) and the energy endpointer. |
| `internal/calltest` | Fakes of the ports for tests (clock, STT, LLM, TTS, output, validator). |
| `cmd/call`, `cmd/call-client` | Thin `main`s: an `app` struct holds the parts. |
| `Dockerfile`, `charts/jayantic-call`, `grafana/dashboards/` | Image, Helm chart and Grafana dashboard ([docs/deploy.md](docs/deploy.md)). |

Kept on purpose (Jan's Go conventions): `State`, `Role`, `EndReason`, `FailureKind` and `MarkKind` are small closed enums; `Settings`, `SessionConfig`, `OpenRequest`, `Clip`, `Mark`, `Failure`, `Tool`, `ToolCall`, `config.Config`, `jwtauth.Config`, `wsapi.Options` and `callclient.Options` are plain settings or data structs without a rule; sentinel errors (`ErrUnauthorized`, `ErrForbidden`, `ErrSessionNotFound`, `ErrCallEnded`) are matched with `errors.Is`. Values with a rule are opaque structs made by `Parse…`/`New…`.

## Tests

```bash
go build ./... && go vet ./... && go test -race ./...
golangci-lint run ./...      # or the podman line in the Go conventions, version v2.16.0
```

Table tests for the rules (values, state machine, history truncation, chunker, config); the domain against fakes (`internal/call`, with a manual clock for maximum duration, resume window, token expiry and idle handling); the JWT validator against a fake JWKS server with a locally generated key; the adapters against `httptest` servers; the transport against the real `call.Service` with fake STT, LLM and TTS over a real WebSocket (`internal/wsapi/wsapi_test.go` is the end-to-end test: a full turn, barge-in, reconnect and resume, maximum duration, token renewal, protocol violations); the test client against the same setup (`internal/callclient`). Not covered by tests: a real microphone and headset, a real Pocket ID token, the gateways.
