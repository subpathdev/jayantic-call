# Call protocol, version 1

The wire protocol between a Jayantic client (Android, iPhone, test client) and the call service: one WebSocket per call, JSON text messages for control, binary messages for audio. This document is the source for the OpenAPI/AsyncAPI spec and the client implementations; the service code in `internal/wsapi` is the reference. Where it differs from the design note *Jayantic Real Call Mode* (section 3) the differences are listed in [Deviations](#deviations-from-the-design-note).

## 1. Connection

| | |
| :--- | :--- |
| URL | `wss://mcp.subpath.de/voice/v1/call` (public, behind the gateways). The service itself serves both `/voice/v1/call` and `/v1/call`, so a gateway may or may not strip the `/voice` prefix. |
| Method | `GET` with the WebSocket upgrade, HTTP/1.1. |
| Subprotocol | `Sec-WebSocket-Protocol: jayantic.call.v1`. A request that does not offer it gets `400`. |
| Authentication | `Authorization: Bearer <access token>` on the upgrade request: a Pocket ID access token for the audience `https://mcp.subpath.de/voice` (ADR-0030). Missing, malformed, expired or wrong-audience tokens get `401` with `WWW-Authenticate: Bearer error="invalid_token"`; a person who is not on the service's allow-list gets `403`. The token goes in the header, never in the URL. |
| Compression | None. Do not offer `permessage-deflate` (the audio is PCM; the gateway strips the extension anyway). |
| Message size | At most 64 KiB per message. |

The gateway checks the token **only at the upgrade**. The service enforces everything after that itself: renewal (section 6), maximum duration and idle time (section 8).

## 2. Messages in short

Text messages are JSON objects with a `type`. Unknown fields are ignored in both directions. An unknown `type` from the client gets a non-fatal `error` with code `unsupported`; clients must ignore unknown types from the server.

Binary messages carry audio (section 3).

Client to server: `hello`, `speech.start`, `speech.end`, `speech.cancel`, `interrupt`, `token`, `ping`, `bye` (and `confirm`, reserved: answered with `error unsupported`; a confirmation is answered by voice, section 5.4).

Server to client: `ready`, `state`, `transcript.final`, `reply.text`, `audio.start`, `audio.end`, `turn.done`, `turn.cancelled`, `tool`, `token.expiring`, `token.ok`, `error`, `bye`, `pong`.

## 3. Audio

**Client to server (microphone).** PCM signed 16-bit little-endian, mono, **16000 Hz**, in frames of 20 ms (640 bytes; other lengths from 2 to 8192 bytes work, but must hold whole samples). Binary message layout, big-endian numbers:

```
offset  size  field
0       1     kind      = 1 (microphone)
1       4     turn_id   = 0 (unused from the client)
5       2     sentence  = 0 (unused from the client)
7       n     payload   PCM
```

Frames are only used between `speech.start` and `speech.end`; frames outside are dropped by the service. The client sends the **pre-roll** (about 300 ms captured before the endpointer fired) right after `speech.start`, then every frame until `speech.end`; the last frame sent before `speech.end` is the last one of the hangover. Frames are not acknowledged. A client may also stream continuously (the service drops what it does not need), but it should not: 32 kB/s is about 115 MB per hour on mobile data.

Limits: at most 200 binary messages per second (a token bucket; four times real time), otherwise the service closes with `4429`. An utterance is at most 30 s of audio; at that length the service ends it itself and ignores further frames until the next `speech.start`. An utterance shorter than 200 ms is dropped (the state returns to `listening`, no model call).

**Server to client (speech).** Binary messages with the same header:

```
0       1     kind      = 2 (speech)
1       4     turn_id   the turn this audio answers (u32, from 1)
5       2     sentence  index of the sentence within the answer (u16, from 0)
7       n     payload   PCM s16le mono, 20 ms per message, at the rate of the sentence's audio.start
```

The sample rate of a sentence is in its `audio.start` (22050 Hz with the current Piper voices; it can differ per voice, so do not hard-code it; the `ready` message announces the default).

**Pacing.** The service does not send a whole answer at once: it sends each frame at most **400 ms** ahead of the time it would be played if playback started with the first frame. A client needs a small jitter buffer (100 to 200 ms is enough on Wi-Fi and LTE) and plays frames in arrival order without gaps. Because of the pacing, a barge-in wastes at most a few hundred milliseconds of audio on the wire, and the service's own estimate of what was played is close to the truth.

## 4. Call lifecycle

```mermaid
sequenceDiagram
  participant C as Client
  participant S as Call service
  C->>S: GET /voice/v1/call (Bearer token, subprotocol)
  S-->>C: 101 Switching Protocols
  C->>S: hello
  S-->>C: ready (session_id, limits)
  S-->>C: state listening
  loop every turn
    C->>S: speech.start
    S-->>C: state hearing
    C->>S: binary mic frames (pre-roll, speech, hangover)
    C->>S: speech.end
    S-->>C: state thinking
    S-->>C: transcript.final
    S-->>C: reply.text, audio.start, binary speech frames, audio.end (per sentence)
    S-->>C: state speaking
    S-->>C: turn.done
    S-->>C: state listening
  end
  C->>S: bye
  S-->>C: close 1000
```

The client must send `hello` within **10 s** of the upgrade (otherwise close `4408`); it must be the first message. `ready` is always the first message the service sends, before the first `state`.

### 4.1 States

The service owns the state machine and reports every change with `state`. The client does not need to track it beyond what it uses for its own UI.

```mermaid
stateDiagram-v2
  [*] --> listening: ready
  listening --> hearing: speech.start
  hearing --> thinking: speech.end
  hearing --> listening: speech.cancel / too short
  thinking --> speaking: first audio
  thinking --> interrupted: speech.start / interrupt
  speaking --> listening: all audio sent
  speaking --> confirming: the question of a write tool was sent
  confirming --> hearing: speech.start (the answer)
  confirming --> listening: 30 s without an answer / interrupt (question cut off)
  speaking --> interrupted: speech.start / interrupt
  interrupted --> hearing: speech.start
  interrupted --> listening: interrupt (no speech follows)
  listening --> thinking: service question "still there?"
  listening --> reconnecting: connection lost
  hearing --> reconnecting: connection lost
  thinking --> reconnecting: connection lost
  speaking --> reconnecting: connection lost
  confirming --> reconnecting: connection lost
  reconnecting --> listening: resumed
  listening --> [*]: bye / idle / max duration
```

| `state` | Meaning |
| :--- | :--- |
| `listening` | Nothing is going on. After `speaking` it means the service has **sent** the whole answer; the client may still be playing the last 400 ms. |
| `hearing` | The service is collecting an utterance. |
| `thinking` | Speech-to-text, model or speech synthesis is running; no audio yet. |
| `speaking` | Audio of the answer is being sent. |
| `confirming` | The service asked "Soll ich …?" before a tool that changes something, sent the whole question and waits for the user's yes or no (section 5.4). The client treats it like `listening`: the microphone is open for the answer. |
| `interrupted` | A running turn was cancelled (transient; followed by `hearing` or `listening` within milliseconds). |
| `reconnecting` | Only seen by a client whose connection was replaced; a dropped connection cannot receive it. |
| `idle` | The call ended. |

The state `connecting` of the design note does not exist on the wire (it is the client's own state before `ready`). `confirming` is entered from `speaking` (not from `listening` as in the note), because the question is an answer of its own.

## 5. Messages

All JSON examples are complete messages. `turn_id` is a positive integer, counted per call from 1 and never reused; it survives a resume. `t_ms` is a client timestamp in milliseconds on any monotonic client clock; the service only logs it (latency numbers of the service start at the last voiced frame, which is `hangover_ms` before the arrival of `speech.end`, or at that arrival if the client sends no `hangover_ms`).

### 5.1 Client to server

**`hello`** (first message, once)

```json
{"type":"hello","v":1,"client":{"platform":"android","version":"0.3.1"},"lang":"de","voice":"",
 "audio_in":{"codec":"pcm_s16le","rate":16000,"frame_ms":20},"session_id":"","last_turn_id":0}
```

| Field | Type | Rules |
| :--- | :--- | :--- |
| `v` | int | must be `1`; anything else closes with `4400` |
| `client.platform`, `client.version` | string | free text for logs |
| `lang` | string | two lower-case letters, default `de`; used for speech-to-text and for the "still there?" question |
| `voice` | string | optional text-to-speech voice, 1 to 64 characters of `[A-Za-z0-9._:-]`; empty lets the service choose per sentence |
| `audio_in` | object | must be `{"codec":"pcm_s16le","rate":16000}`; `frame_ms` is informative. `opus` is reserved for a later version |
| `session_id` | string | the `session_id` of a call to resume (section 7); empty starts a new call |
| `last_turn_id` | int | the newest `turn_id` the client has seen; informative in v1 |

**`speech.start`** `{"type":"speech.start","t_ms":123456}` — the client's endpointer decided that speech began. Starts an utterance in `listening`. In `thinking` or `speaking` it is an **implicit barge-in** (section 5.3).

**`speech.end`** `{"type":"speech.end","t_ms":125000,"hangover_ms":500}` — the endpointer decided the utterance is over (after its hangover). The service transcribes what it received since `speech.start`. `hangover_ms` is optional (0 to 5000, larger values count as 5000): how long the endpointer waited after the last voiced frame. The service takes the last voiced frame to be that long before the arrival of `speech.end`, so its latency metrics (`docs/metrics.md`) measure from the last word, like the client does; without it they start at the arrival of `speech.end`.

**`speech.cancel`** `{"type":"speech.cancel"}` — the speech was too short to count; the service drops the buffer and returns to `listening`.

**`interrupt`** `{"type":"interrupt","turn_id":4,"played_ms":2350}` — barge-in: the client has already stopped and flushed its playback. `played_ms` is how much of the answer's audio (all sentences of the turn, counted from the first frame) the client really played. The service cancels speech-to-text, model and speech synthesis, drops queued sentences, and keeps in the history **only the whole sentences that fit into `played_ms`** (a sentence cut in the middle is not kept). An `interrupt` for a turn that already finished sending still corrects the history the same way (this is the normal case near the end of an answer). An `interrupt` for any other turn is ignored. After an `interrupt` the state is `listening`; the client sends `speech.start` for the user's new utterance as usual.

**`token`** `{"type":"token","access_token":"…"}` — a fresh access token of the same person (section 6). The service answers `token.ok`, or a non-fatal `error` with code `token_invalid` (the call goes on until the old token's expiry plus grace).

**`ping`** `{"type":"ping"}` — answered with `pong`. Optional: the service also sends WebSocket ping frames every 15 s, which every WebSocket library answers by itself.

**`bye`** `{"type":"bye"}` — the client ends the call; the service closes with `1000`.

**`confirm`** reserved for spoken-confirmation buttons (`{"type":"confirm","call_id":"…","approved":true}`); in v1 the service answers `error unsupported`.

### 5.2 Server to client

**`ready`**

```json
{"type":"ready","session_id":"3f2a…(32 hex)","resumed":false,"last_turn_id":0,
 "audio_out":{"codec":"pcm_s16le","rate":22050,"frame_ms":20},
 "limits":{"max_call_s":1800,"resume_window_s":60},"token_expires_in_s":600}
```

`session_id` identifies the call for a resume; treat it like a secret (it only works together with a valid token of the same person). `last_turn_id` is the newest turn the service has made. `limits.max_call_s` is the maximum duration from the first `ready`; `resume_window_s` is how long a dropped call is kept.

**`state`** `{"type":"state","state":"listening"}` — see section 4.1.

**`transcript.final`** `{"type":"transcript.final","turn_id":4,"text":"Wie wird das Wetter morgen?"}` — what the service heard. `transcript.partial` is reserved and not sent in v1 (speaches has no partial results).

**`reply.text`** `{"type":"reply.text","turn_id":4,"sentence":0,"text":"Morgen wird es sonnig."}` — the sentence about to be spoken, for captions. Sent when the sentence leaves the sentence chunker, a little before its audio.

**`audio.start`** `{"type":"audio.start","turn_id":4,"sentence":0,"rate":22050,"duration_ms":2150}` — the binary frames of this sentence follow. `duration_ms` is the length of the whole sentence.

**`audio.end`** `{"type":"audio.end","turn_id":4,"sentence":0}` — all frames of this sentence were sent.

**`turn.done`** `{"type":"turn.done","turn_id":4}` — the whole answer was sent (the last `audio.end` came before). Not sent for a cancelled turn.

**`turn.cancelled`** `{"type":"turn.cancelled","turn_id":4}` — the turn was stopped by an `interrupt`, an implicit barge-in or a connection change. The client discards unplayed audio of that turn (it normally has already).

**`token.expiring`** `{"type":"token.expiring","in_s":58}` — send a fresh `token` now (section 6).

**`token.ok`** `{"type":"token.ok"}` — the new token was accepted.

**`error`** `{"type":"error","code":"stt_failed","message":"stt failed","fatal":false}`

| `code` | `fatal` | Meaning |
| :--- | :--- | :--- |
| `stt_failed`, `model_failed`, `tts_failed` | no | A stage of the turn failed; the service goes back to `listening`. The client may tell the user. |
| `unsupported` | no | Unknown message type, or `confirm` (answer by voice). |
| `bad_frame` | no | A binary message was malformed and ignored. |
| `token_invalid` | no | The token of a `token` message was refused. |
| `protocol` | yes | Malformed JSON or a bad message; the service closes with `4400`. |
| `session_not_found` | yes | Resume failed; the service closes with `4404`. |
| `busy` | yes | Too many calls; closes with `4503`. |
| `internal` | yes | Closes with `4500`. |

`message` is for logs and developers, not for the user; it never contains what was said.

**`tool`** `{"type":"tool","turn_id":7,"name":"add_items","phase":"confirm","expires_s":30}` — a tool call of the model, for the client's display (a spinner, a chip "Einkaufsliste"). It carries **never arguments or results**; what the user needs to hear arrives as `reply.text` and audio. Only tools of the service's catalogue are named; `expires_s` is present only with `confirm`.

| `phase` | Meaning |
| :--- | :--- |
| `started` | The call runs now (a read tool at once, a write tool after the user's yes). |
| `done` | It succeeded. |
| `failed` | It failed: the person may not use it, the arguments did not fit, the server was unreachable, or it timed out. The model tells the user. |
| `confirm` | A write tool waits for the user's yes (state `confirming` follows `turn.done`; the order is `turn.done`, `state confirming`, `tool … confirm`). `expires_s` is how long the service waits. |
| `declined` | The user said no, or the answer was unclear twice. Nothing ran. |
| `cancelled` | Nothing ran because the user cut the question off, did not answer in time, or the connection was lost. |

**`bye`** `{"type":"bye","reason":"max_duration"}` — the service ends the call; the close frame follows. `reason`: `max_duration`, `idle`, `token_expired`, `replaced`, `shutdown`.

**`pong`** `{"type":"pong"}`.

The service's own question "Bist du noch da?" (section 8) is a turn like any other for the audio messages (`reply.text`, `audio.start`, frames, `audio.end`, `turn.done`), but it has no `transcript.final` and does not enter the history.

### 5.3 Barge-in, step by step (client)

1. The endpointer sees speech for 200 to 300 ms while the assistant is `thinking` or `speaking` (or the client still plays audio). The debounce keeps a cough from cutting the answer.
2. **Stop and flush playback first**, then note `played_ms` (audio of the current turn really played).
3. Send `interrupt` with the current `turn_id` and `played_ms`, then `speech.start`, the pre-roll, the speech frames and `speech.end` as for any utterance.
4. Drop binary frames of cancelled turns that are still in flight (their `turn_id` is older than the newest `turn.cancelled`/`transcript.final`).

If the client cannot know the turn (the question is still being transcribed), it just sends `speech.start`: the service cancels the turn itself and estimates what was heard from what it sent and the time since. The measured stop time on the service side is 0 to 1 ms after the message arrives.

### 5.4 Tool calls and the spoken confirmation

When the person may use tools (an allow-list in the service; without a rule there are none). The notes are reached with the token the client sends (ADR-0033), so renewing it in time also keeps those tools working, the model may call them during a turn. For the client this changes nothing about the audio messages: a turn is still `transcript.final`, `reply.text`, audio, `turn.done`. The extra messages are `tool` events and the state `confirming`.

**Read tools** (for example `list_items`, `list_tasks`) run at once: `tool started`, `tool done`, then the answer is spoken as usual. The turn is a little longer (about 0.2 to 0.3 s more before the first word, measured).

**Write tools** (`add_items`, `check_items`, `update_items`, `remove_items`, `add_task`, `update_task`) never run without a yes:

```mermaid
sequenceDiagram
  participant C as Client
  participant S as Call service
  C->>S: speech "Setz Milch auf die Liste" (speech.start … speech.end)
  S-->>C: transcript.final
  S-->>C: reply.text "Soll ich Milch auf die Einkaufsliste setzen?" + audio
  S-->>C: turn.done
  S-->>C: state confirming
  S-->>C: tool add_items confirm (expires_s 30)
  C->>S: speech "Ja, bitte" (speech.start … speech.end)
  S-->>C: transcript.final
  S-->>C: tool add_items started, tool add_items done
  S-->>C: reply.text "Ich habe Milch auf die Liste gesetzt." + audio
  S-->>C: turn.done, state listening
```

1. The question is built **by the service** from the structured arguments of the call, not by the model, and is spoken like any answer. It names every item the call would change (at most 8 per call; more are refused and the model is told).
2. After the whole question was sent the state is `confirming`. The user's next utterance is the answer; the client sends it as for any utterance. There is no separate protocol message for it (the reserved `confirm` message is not used).
3. The answer is decided by a strict rule (`call.ParseAnswer`, German and English words together): **yes** only if every word is a yes word ("ja", "mach das", "okay", "yes please") or a filler ("bitte", "das") and there is no no-word; **no** if a no-word is there and no yes-word ("nein", "lieber nicht", "stopp", "abbrechen"); everything else is unclear ("ja aber mit Hafermilch", "vielleicht", "ja nein", a new question). A reply of more than 8 words is unclear.
4. Yes: the call runs, `tool started`, `tool done`, and the model answers with the result. No: the service says "Okay, ich habe nichts geändert." and nothing ran (`tool declined`). Unclear: the service asks once more ("Das habe ich nicht verstanden. Bitte sag Ja oder Nein. Soll ich …?"); unclear again counts as no ("Ich habe dich nicht verstanden, deshalb habe ich nichts geändert.").
5. **Nothing else counts as a yes**: not silence, not a barge-in, not a reconnect. If the user speaks **while the question is still being sent** (`speech.start` in `speaking`), or sends an `interrupt` that shows the question was cut off (`played_ms` shorter than the question by more than 400 ms), the action is cancelled (`tool cancelled`) and the utterance is handled as a new turn. No answer within `CALL_CONFIRM_TIMEOUT` (30 s) cancels it and returns to `listening` without a spoken message. A connection loss cancels it; a resumed call starts in `listening` with nothing pending.
6. A client that has a "yes"/"no" button could later send the reserved `confirm`; v1 answers `error unsupported`.

The call history keeps the dialogue as spoken: the user's request, the question, the user's answer and the final answer. Tool arguments and results are not kept after the turn.

## 6. Token lifetime

The access token lives 10 minutes (ADR-0030); a call lasts up to 30. The service remembers the token's expiry and the person (`sub`).

1. At `exp − 60 s` the service sends `token.expiring`. The client refreshes its token (it should do so earlier on its own) and sends `token`.
2. The service validates it exactly as at the upgrade (signature, issuer, audience, expiry, allow-list) and requires the **same subject**. On success: `token.ok` and the new expiry. On failure: a non-fatal `error token_invalid`; the client may try again.
3. If no valid token arrived by `exp + 15 s`, the service sends `bye` with reason `token_expired` and closes with `4401`. The client may reconnect with a fresh token and `session_id` (section 7).

A revoked refresh token therefore ends the call within one token lifetime at the latest, and the maximum duration (section 8) bounds it in any case.

## 7. Reconnect and resume

Mobile networks drop connections, and a gateway restart cuts every call. A call survives that:

- When the connection ends without `bye`, the service keeps the call (history, language, turn counter, no audio) for **60 s**, state `reconnecting`. A running answer is cancelled; its history is cut to what was heard, estimated from what was sent and when (the same rule as an implicit barge-in).
- The client reconnects with a fresh upgrade (and a valid token) and sends `hello` with the old `session_id`: backoff 0.5, 1, 2, 4 s (then every 4 s), give up after 60 s; on Android, retry at once when the network callback reports a new network.
- The service attaches the new connection and answers `ready` with `resumed: true` and the same `session_id`, then `state listening`. `turn_id`s continue. An answer cut off by the drop is **not** replayed; the client discards its unplayed audio and the user asks again.
- A resume works only for the same person. An unknown, expired or foreign `session_id` ends with an `error session_not_found` and close `4404`; the client then starts a new call (`session_id` empty).
- If the old connection is still open (the service has not noticed the drop yet), the resume takes the call over and the old connection is closed with `4409` (`bye` reason `replaced`).
- A new call (empty `session_id`) of a person who already has a call **ends the old one** (`bye` reason `replaced`, close `4409`): one call per person at a time.
- The maximum duration counts from the first `ready` and is not extended by a resume.

## 8. Timers and limits

| Limit | Default | Behaviour |
| :--- | :--- | :--- |
| Hello timeout | 10 s | close `4408` |
| Maximum call duration | 30 min (`CALL_MAX_DURATION`) | `bye` `max_duration`, close `4410`; also while the call is parked |
| Resume window | 60 s | afterwards the call is gone |
| "Still there?" | after 60 s of silence while `listening` | the service speaks "Bist du noch da?" (`Are you still there?` for `lang` other than `de`) |
| End after silence | 120 s of silence | `bye` `idle`, close `4411`. Any `speech.start` or `interrupt` resets both timers |
| Confirmation | 30 s (`CALL_CONFIRM_TIMEOUT`) | no answer to a read-back: the action is cancelled, back to `listening` |
| Tool call | 15 s (`CALL_TOOL_TIMEOUT`) | the call fails with `tool failed`, the model tells the user; at most 4 model rounds per turn |
| Token grace | 15 s after expiry | see section 6 |
| WebSocket ping | every 15 s from the service, answer within 10 s | an unanswered ping ends the connection (the call is parked) |
| Binary messages | 200 per second | close `4429` |
| Utterance | 30 s, at least 200 ms | see section 3 |
| Calls held | 8 | close `4503` |

## 9. Close codes

| Code | Meaning | Client action |
| :--- | :--- | :--- |
| `1000` | Normal (after `bye`) | none |
| `1001` | Service shutting down | reconnect with `session_id` (another instance has no state: expect `4404`, then start anew) |
| `4400` | Protocol error | fix the client; do not retry blindly |
| `4401` | Token expired and not renewed | log in again or refresh, then reconnect |
| `4403` | Not allowed | stop |
| `4404` | Nothing to resume | start a new call |
| `4408` | No `hello` in time | reconnect |
| `4409` | Replaced by another connection or call | stop (do not fight the new connection) |
| `4410` | Maximum call duration | tell the user; a new call may start |
| `4411` | Ended after silence | tell the user |
| `4429` | Too many frames | fix the client |
| `4500` | Internal error | reconnect with backoff |
| `4503` | Service busy | retry later |
| `1006` (local) | Connection lost without a close frame | reconnect with `session_id` |

## 10. Privacy

The service stores no audio and writes no text anywhere: audio exists in memory for the length of an utterance, transcripts and answers only in the in-memory history of the call (dropped with the call, at the latest 60 s after the connection ended). Logs carry the call ID, the person's `sub`, state changes, stage latencies and error classes, never audio or text. For tool calls they carry the tool name, the outcome, the duration and how a confirmation ended (yes, no, unclear, timeout, interrupted), never the arguments, the read-back or the result. The access token is never logged.

## Deviations from the design note

The design note (section 3, "Protocol (for the spec)") was a proposal; v1 differs as follows:

| Note | v1 | Why |
| :--- | :--- | :--- |
| `audio.end` carries `last` | `audio.end` has no `last`; the new `turn.done` marks the end of the answer | the service cannot know a sentence is the last one when it finishes sending it (the model may still be writing) |
| `ready.audio_out` has `rate` 22050 or 24000 | per-sentence `rate` in `audio.start`, default in `ready` | voices may differ |
| `hello` without voice | optional `voice` | decision 7 and voice-router's per-sentence choice stay the default |
| `hello.session_id`, `last_turn_id` | same; `last_turn_id` is informative | |
| `interrupt` sets state `interrupted` for the next utterance | `interrupt` ends in `listening`; `interrupted` is transient | an interrupt without speech (a button) must not leave the call stuck |
| `speech.start`/`speech.end` only | added `speech.cancel` | the client VAD drops too-short speech |
| — | added `token.ok`, `bye` (server), `turn.done` | clients need an answer to `token` and a reason for a service-side end |
| `tool.call` (`summary`), `confirm.request` | replaced by `tool` (`name`, `phase`, never arguments) | the question is spoken and shown as `reply.text`, so a separate prompt message would repeat it; no `expires_s` outside the `confirm` phase |
| `confirm` (button) | reserved, answered with `error unsupported` | the yes or no is spoken (section 5.4) |
| state `confirming` after `listening` | entered after `speaking` | the question is an answer of its own |
| `transcript.partial` | reserved, not sent | no partial results from speaches |
| `limits.max_call_s` | plus `resume_window_s`, `token_expires_in_s` | |
| Mic frames only inside speech | same (explicit) | |
