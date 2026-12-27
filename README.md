# jayantic-call

The call service of the Jayantic voice assistant: **one WebSocket per call** (JSON control messages plus binary 16 kHz PCM frames), a streaming pipeline with barge-in, and the existing backends on the GPU box `llm` (Whisper and Piper through speaches and voice-router, Ollama `gemma4`). Design: the vault note *Jayantic Real Call Mode*; login: ADR-0030; tool calls: ADR-0032 and ADR-0033. The wire protocol is in [docs/protocol.md](docs/protocol.md).

```
client mic ─▶ client VAD ─▶ WebSocket ─▶ utterance buffer ─▶ Whisper ─▶ text ─▶ history + prompt
     ▲                                                                              │
     │ interrupt{played_ms}: cancel STT/model/TTS,                                  ▼
     │ keep only what was heard                          Piper ◀─ sentence chunker ◀─ Ollama stream
 playback ◀─ paced binary frames (≤ 400 ms ahead) ◀──────── sentence queue ◀──────────┘
```

Status: v1 plus tool calls (shopping and notes, with a spoken confirmation for changes; off until configured, see [Tools](#tools)). No recording.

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
| `CALL_BACKEND_KEY_FILE` | none | file with a fixed API key for the backends (read at start, never logged). Without it, each request carries the caller's own login token (https or this machine only) |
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
| `CALL_TOOLS_SHOPPING_URL` | empty = off | MCP endpoint of the shopping list, e.g. `https://mcp.home.subpath.de/shopping/mcp` ([Tools](#tools)) |
| `CALL_TOOLS_SHOPPING_KEY_FILE` | none | without it the caller's own login token is sent (must be https); with it, the service's key for that endpoint and the caller's `sub` as `X-Authenticated-Subject` |
| `CALL_TOOLS_NOTES_URL` | empty = off | the notes' call route, e.g. `https://mcp.home.subpath.de/call/notes/mcp`. No key: the caller's own login token is sent (must be https) |
| `CALL_TIMEZONE` | `Europe/Berlin` | time zone in which the model is told today's date (only for people with tools) |
| `CALL_TOOLS_ALLOW` / `CALL_TOOLS_ALLOW_FILE` | empty = nobody has tools | per-person allow-list: rules `subject=grant,grant` separated by `;` or new lines (the file: one per line, `#` comments); a grant is a tool name, an endpoint (`shopping`, `notes`) or `*` |
| `CALL_TOOL_TIMEOUT`, `CALL_CONFIRM_TIMEOUT`, `CALL_TOOL_ROUNDS` | `15s`, `30s`, `4` | one tool call, the wait for a yes or no, model rounds per turn |
| `CALL_TOOL_PROMPT` | German tool prompt | added to the system prompt of a person who has tools |
| `CALL_LOG_LEVEL`, `CALL_SHUTDOWN_GRACE` | `info`, `10s` | |

Logs are JSON lines with the call ID and the person's `sub`: call start and end, interrupts, per-turn stage latencies (`first audio` line), errors. They never carry audio, transcripts or answers, and never a token.

## Tools

The model can call tools during a call. The service logs in to the tool servers, and to the model and speech backends, **as the person**:

| Endpoint | Login | Gateway |
| :--- | :--- | :--- |
| model, speech-to-text, text-to-speech | **the caller's own token**: the Voice access token of the call, the newest one the phone has sent, only while it is valid | validates it and checks the person there |
| notes, shopping | **the caller's own token** (ADR-0033) | validates it on a call route of its own and checks the person there; no key exists |

A fixed key can still be configured for the backends (`CALL_BACKEND_KEY_FILE`) and for shopping (`CALL_TOOLS_SHOPPING_KEY_FILE`, then with the caller's `sub` as `X-Authenticated-Subject`, ADR-0032), for a gateway that has no token route.

The token is held in memory for the call, never logged and sent only to the configured URLs (redirects are refused, plain http only to this machine). A call without a valid token reaches neither tools nor backends until the phone renews it. The development validator's key is never forwarded, so local runs with it need `CALL_BACKEND_KEY_FILE`.

**The shopping list**, in the service's own catalogue (`internal/shoptools`; the catalogue, not the server, says what changes something):

| Tool | Effect | Spoken confirmation |
| :--- | :--- | :--- |
| `list_items`, `list_categories` | read | no, runs at once |
| `add_items`, `check_items`, `update_items`, `remove_items` | write | yes: "Soll ich Milch auf die Einkaufsliste setzen?" |

Left out on purpose: `clear_bought` (archives every bought item at once; too much for one spoken yes) and the category tools `save_category`, `rename_category`, `merge_categories`, `delete_category`, `remove_category_name` (rare, structural, hard to read back in a sentence; the web app is the place). The service offers the model only catalogue tools the person may use, whatever the server lists.

**Notes and tasks** (`internal/notestools`, subpathdev/notes-mcp) are one person's: give the grant `notes` to nobody else (`*` includes it), and the gateway route checks the person's token too.

| Tool | Effect | Spoken confirmation |
| :--- | :--- | :--- |
| `list_tasks`, `search_notes`, `read_note`, `list_unclosed_days` | read | no, runs at once |
| `add_task`, `update_task` | write (one commit) | yes: "Soll ich die Aufgabe „…“ anlegen, fällig am …?" |

Only single tasks can change, because only there can one sentence say everything that will be written. `add_task` reads the whole description back (up to 200 characters, one line) and refuses ids and dependencies. Left out: `write_note` and `edit_note` (a note's new text cannot be approved by ear), `create_note`, `set_adr_status`, `close_day` and `list_notes`. Note content goes to the model on `llm` and is spoken back; it is not logged and not stored (the history lives in memory for the call). A tool result is cut at 8 KiB, so a long note is read only in part.

**Who may use what.** Default deny: a person without an allow rule has no tools and the call is chat only. Set the rule with the person's Pocket ID `sub` (the user ID, as in `CALL_ALLOW_SUBJECTS`; it is the `sub` claim of an access token, or the user's ID in Pocket ID's admin UI):

```bash
CALL_TOOLS_SHOPPING_URL=https://mcp.home.subpath.de/shopping/mcp
CALL_TOOLS_SHOPPING_KEY_FILE=/secrets/tools-shopping/key
CALL_TOOLS_ALLOW='<jan-sub>=shopping;<partner-sub>=list_items,list_categories,add_items'
```

A grant names a tool, an endpoint or `*`; a typo is an error at start. In the Helm chart: `tools.shopping.url` with its `key.existingSecret`, `tools.notes.url` and `tools.allow` (a list of such rules).

**Confirmation.** A write tool never runs without the user's yes. The service speaks a read-back that it builds from the structured arguments (not the model), the state is `confirming`, and the next utterance is decided by a strict rule (`call.ParseAnswer`, German and English; anything unclear counts as no and is asked once more). Silence (30 s), a barge-in over the question, a cut-off `interrupt` and a lost connection cancel the action. The protocol is in [docs/protocol.md](docs/protocol.md), section 5.4. Logs carry the call ID, the person, the tool name, the outcome and how the confirmation ended, never arguments, read-backs or results.

**MCP client.** `internal/mcpclient` uses the official Go SDK (`github.com/modelcontextprotocol/go-sdk`, Apache-2.0, v1 line, the same library the shopping server is built on). With the caller's token it keeps one MCP session per call, which reads that call's newest token for every request; with a service key, one session per person with the key and subject header fixed on it. Either way a request of one person cannot carry another's identity. The tool list is cached per endpoint (10 min); a session the server lost is replaced once. Results are text content only, cut at 8 KiB.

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
| `internal/call` | **Domain.** Opaque values (`CallID`, `Subject`, `Language`, `Voice`, `TurnID`, `Token` (redacted), `PCM`), enums (`State`, `Role`, `EndReason`), the ports (`Transcriber`, `Chat`/`TokenStream`, `Synthesizer`, `TokenValidator`, `Access`, `Warmer`, `ToolRunner`/`ToolDef`/`ToolBackend`/`ToolChat`, `Output`, `Observer`, `Metrics`, `Clock`), the per-call `Session` (state machine, turn pipeline, barge-in, history truncation to what was heard, sentence `Chunker`) and the `Service`/`Call` use cases (open, resume, maximum duration, token renewal, idle handling, one call per person), and the tools: the `Toolbox` (catalogue, per-person allow-list with default deny, write tools only with an `Approval` that only the confirmation flow can make), the model/tool loop and the confirmation (state `Confirming`, `ParseAnswer`). Knows nothing about HTTP, WebSocket, MCP, Ollama or files. |
| `internal/wsapi` | **Transport.** The wire types (`messages.go`), the binary frame codec, the paced `output` (implements `call.Output` for one connection) and the HTTP/WebSocket `Handler`. Depends only on `call.Service`. |
| `internal/speaches` | Adapter: `Transcriber` (`/v1/audio/transcriptions`) and `Synthesizer` (`/v1/audio/speech` through voice-router, raw PCM). |
| `internal/ollama` | Adapter: `Chat` and `ToolChat` over `/v1/chat/completions` server-sent events, `reasoning_effort: none`; the `tools` parameter and tool messages in the OpenAI shape. |
| `internal/mcpclient` | Adapter: `ToolBackend` over Streamable HTTP MCP (official Go SDK): the caller's token or a service key with the subject header, cached tool list, size-limited text results. |
| `internal/shoptools` | The shopping catalogue (`ToolDef`s): which tools exist for a call, which change something, and the read-back in German and English. Knows the argument shapes, nothing about MCP. |
| `internal/notestools` | The notes catalogue: reads, and the two task changes with their read-backs. |
| `internal/readback` | Strict argument decoding and the German and English wording shared by the catalogues. |
| `internal/jwtauth` | Adapter: `TokenValidator` for Pocket ID JWTs (JWKS cached, rotation followed, throttled refresh). |
| `internal/devauth` | Adapter: development `TokenValidator` (one API key), off by default. |
| `internal/access` | Adapter: `Access` allow-list. |
| `internal/prommetrics` | Adapter: the domain's `Metrics` port as Prometheus metrics (`jayantic_call_*`) plus the Go and process collectors, served at `/metrics`. |
| `internal/warmup` | Adapter: `Warmer` (one tiny request to each backend at call start). |
| `internal/speaches`, `internal/upstream` | Adapters: STT/TTS over HTTP. A transient upstream failure (502/503/504 or a transport error, never a cancel) is retried once after 100 ms; synthesis runs at most a few sentences ahead of playback. |
| `internal/obslog` | Adapter: `Observer` as slog lines (call ID, subject, latencies; no content). |
| `internal/upstream` | Backend HTTP client with the caller's token or an optional API key (`Key`, redacted). |
| `internal/clock`, `internal/wav` | System clock; WAV helpers. |
| `internal/config` | Environment to validated settings. |
| `internal/callclient`, `internal/vad` | The test client's logic (protocol client, sources, speaker, report) and the energy endpointer. |
| `internal/calltest` | Fakes of the ports for tests (clock, STT, LLM, TTS, output, validator). |
| `cmd/call`, `cmd/call-client` | Thin `main`s: an `app` struct holds the parts. |
| `Dockerfile`, `charts/jayantic-call`, `grafana/dashboards/` | Image, Helm chart and Grafana dashboard ([docs/deploy.md](docs/deploy.md)). |

Kept on purpose (Jan's Go conventions): `State`, `Role`, `EndReason`, `FailureKind`, `MarkKind`, `Answer`, `ConfirmResult`, `ToolOutcome` and `ToolPhase` are small closed enums; `Settings`, `SessionConfig`, `OpenRequest`, `Clip`, `Mark`, `Failure`, `ToolSpec`, `ToolCall`, `ToolRule`, `ToolEvent`, `Message`, `Reply`, `ToolPlan`, `config.Tools`, `config.Config`, `jwtauth.Config`, `wsapi.Options` and `callclient.Options` are plain settings or data structs without a rule; sentinel errors (`ErrUnauthorized`, `ErrForbidden`, `ErrSessionNotFound`, `ErrCallEnded`) are matched with `errors.Is`. Values with a rule are opaque structs made by `Parse…`/`New…`.

## Tests

```bash
go build ./... && go vet ./... && go test -race ./...
golangci-lint run ./...      # or the podman line in the Go conventions, version v2.16.0
```

Table tests for the rules (values, state machine, history truncation, chunker, config); the domain against fakes (`internal/call`, with a manual clock for maximum duration, resume window, token expiry and idle handling); the JWT validator against a fake JWKS server with a locally generated key; the adapters against `httptest` servers; the transport against the real `call.Service` with fake STT, LLM and TTS over a real WebSocket (`internal/wsapi/wsapi_test.go` is the end-to-end test: a full turn, barge-in, reconnect and resume, maximum duration, token renewal, protocol violations; `internal/wsapi/tools_e2e_test.go` runs the tool path over a real WebSocket with the real catalogue, the real MCP client and a fake MCP server: a read, a confirmed write, a declined write, a person without rights); the answer rules, the allow-list, the confirmation flow (yes, no, unclear, silence, barge-in, cut-off interrupt, reconnect, one write at a time) and the read-backs as table tests against fakes; the MCP client against a real SDK server (subject per session, key, recovery, hidden key); the test client against the same setup (`internal/callclient`). Not covered by tests: a real microphone and headset, a real Pocket ID token, the gateways.
