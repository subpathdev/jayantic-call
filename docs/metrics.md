# Metrics

The service exposes Prometheus metrics at `GET /metrics` on the **admin port** (`CALL_ADMIN_ADDR`, default `:9090`), together with `/healthz` and `/readyz`. The call port, which the gateway routes, serves only the WebSocket. Scrape the admin port from inside the cluster (a `ServiceMonitor`/`PodMonitor` or a scrape annotation; none is part of this repo).

All names start with `jayantic_call_`. Labels are low-cardinality on purpose: **no label holds a call ID, a person (subject) or any text.** Series of every label value exist from the first scrape (with value 0), so `rate()` and alerts work before the first event. The Go runtime (`go_*`) and process (`process_*`) collectors are included.

## What the numbers measure

*End of speech* is the last voiced frame of a question. The service cannot see it; it takes it to be `hangover_ms` (optional field of `speech.end`, see `docs/protocol.md`) before the arrival of `speech.end`. Every `turn_stage` value is the time from that moment, so the stages are cumulative and `first_audio` is the headline "last word to first audio" that the clients measure too. A client that sends no `hangover_ms` makes the service measure from the arrival of `speech.end` instead (about the endpoint hangover shorter) and leaves `endpoint_hangover_seconds` empty. Times come from the service's clock and do not include the network from the service to the client.

## Metrics

| Metric | Type | Labels | Unit | Meaning |
| :--- | :--- | :--- | :--- | :--- |
| `jayantic_call_active_calls` | gauge | | calls | Calls open now, including those kept for a client that dropped and may resume. |
| `jayantic_call_calls_started_total` | counter | | calls | New calls started (a resumption is not counted here). |
| `jayantic_call_calls_ended_total` | counter | `reason` | calls | Calls ended. `reason`: `hangup` (client said bye), `max_duration`, `idle`, `auth_expired` (token ran out without renewal), `replaced` (same person called again), `resume_expired` (connection dropped and the client did not return within the resume window), `dropped`, `shutdown` (service stop). |
| `jayantic_call_duration_seconds` | histogram | | seconds | How long calls lasted, counted when they end. |
| `jayantic_call_resumes_total` | counter | | calls | Calls taken over again after a connection drop. |
| `jayantic_call_connection_drops_total` | counter | | connections | Connections that dropped while the call was kept for resumption. |
| `jayantic_call_turns_total` | counter | | turns | Questions that were transcribed (empty or too short utterances are not turns). |
| `jayantic_call_endpoint_hangover_seconds` | histogram | | seconds | The `hangover_ms` that clients report in `speech.end`: how long their endpointer waited after the last voiced frame. Empty for clients that do not report it. |
| `jayantic_call_turn_stage_seconds` | histogram | `stage` | seconds | End of speech until a stage of the answer. `stage`: `transcript`, `first_token` (first model token), `first_synth` (first sentence synthesised), `first_audio` (first audio handed to the connection; the headline number). |
| `jayantic_call_bargeins_total` | counter | | interruptions | Answers that were interrupted (speech over the answer, or an `interrupt` message). |
| `jayantic_call_bargein_stop_seconds` | histogram | | seconds | From the service learning of the interruption until STT, model, TTS and output are stopped. The time from voice onset to detection on the client (about 250 ms debounce) and from detection to the speaker going silent are client-side; `call-client` reports them. |
| `jayantic_call_token_renewals_total` | counter | `result` | renewals | In-band token renewals; `result`: `ok` or `refused`. |
| `jayantic_call_upgrades_rejected_total` | counter | `reason` | connections | Connections refused before the WebSocket started. `reason`: `no_token`, `expired`, `wrong_audience`, `invalid` (bad signature, unknown key, wrong issuer, wrong person), `not_allowed` (allow-list), `unavailable` (the validator could not decide, for example the JWKS is unreachable). |
| `jayantic_call_backend_errors_total` | counter | `backend`, `kind` | errors | Failed requests to a backend. `backend`: `stt`, `llm`, `tts`. `kind`: `timeout`, `status` (the backend answered with an error status), `cancelled` (cancelled while running), `other` (connection refused or reset, bad data). A request that is retried once and then succeeds is not counted. |

| `jayantic_call_tool_calls_total` | counter | `tool`, `outcome` | calls | Tool calls the model made. `tool`: a tool of the catalogue (`list_items`, `list_categories`, `add_items`, `check_items`, `update_items`, `remove_items`, and the notes tools `list_tasks`, `search_notes`, `read_note`, `list_unclosed_days`, `add_task`, `update_task`), anything else (a name the model made up) is `other`. `outcome`: `ok`, `error` (the tool or its server reported an error, or was unreachable), `timeout`, `denied` (the person may not use it, or no such tool), `invalid` (arguments that did not fit), `cancelled` (a write that was not confirmed: no, unclear, silence, barge-in, connection loss, or a second write in one answer). |
| `jayantic_call_tool_seconds` | histogram | `tool` | seconds | How long a call that ran took at the tool server (not the model, not the confirmation). Calls that did not run are not observed. |
| `jayantic_call_confirmations_total` | counter | `result` | confirmations | Spoken confirmations of write tools, by how they ended. `result`: `yes` (the tool ran), `no`, `unclear` (two answers that were neither), `timeout` (no answer in 30 s), `interrupted` (the user cut the question off, or the connection was lost), `failed` (the question could not be spoken). |

Not exposed in v1: audio bytes in and out, per-person figures. Tool names are the only new labels and come from the service's catalogue, never from the user or the model.

With tools, the stages of a turn that calls a tool are longer by the extra model round: `first_token` is the first piece of the model's first answer (often the tool call itself), `first_synth` and `first_audio` come after the tool result (read tool) or after the read-back (write tool). A turn that answers a yes starts at the user's yes, so its `first_audio` includes the tool call and the model's final answer. The time of the tool call alone is `tool_seconds`.

Buckets: `tool_seconds` 10 ms to 15 s, `turn_stage_seconds` 0.1 to 10 s, `endpoint_hangover_seconds` 0.1 to 3 s, `bargein_stop_seconds` 1 ms to 2.5 s, `duration_seconds` 5 s to 1 h.

## PromQL examples

```promql
# first audio, p50 and p95 over 15 minutes (the headline number)
histogram_quantile(0.95, sum by (le) (rate(jayantic_call_turn_stage_seconds_bucket{stage="first_audio"}[15m])))
histogram_quantile(0.50, sum by (le) (rate(jayantic_call_turn_stage_seconds_bucket{stage="first_audio"}[15m])))

# where the time goes: p95 of each stage
histogram_quantile(0.95, sum by (stage, le) (rate(jayantic_call_turn_stage_seconds_bucket[15m])))

# barge-in stop time, p99
histogram_quantile(0.99, sum by (le) (rate(jayantic_call_bargein_stop_seconds_bucket[1h])))

# error ratio per backend: failed requests per turn
sum by (backend) (rate(jayantic_call_backend_errors_total{kind!="cancelled"}[15m]))
  / ignoring(backend) group_left sum(rate(jayantic_call_turns_total[15m]))

# share of calls that hit the maximum duration
sum(rate(jayantic_call_calls_ended_total{reason="max_duration"}[1h]))
  / sum(rate(jayantic_call_calls_ended_total[1h]))

# resumes per connection drop (1 means every drop came back in time)
sum(rate(jayantic_call_resumes_total[1h])) / sum(rate(jayantic_call_connection_drops_total[1h]))

# refused upgrades by reason
sum by (reason) (rate(jayantic_call_upgrades_rejected_total[15m]))

# tool calls by outcome, and the share that failed (not counting cancelled writes)
sum by (tool, outcome) (rate(jayantic_call_tool_calls_total[1h]))
sum(rate(jayantic_call_tool_calls_total{outcome=~"error|timeout"}[1h])) / sum(rate(jayantic_call_tool_calls_total{outcome!="cancelled"}[1h]))

# tool server latency, p95 per tool
histogram_quantile(0.95, sum by (tool, le) (rate(jayantic_call_tool_seconds_bucket[1h])))

# how confirmations end (share of yes among the answered ones)
sum by (result) (increase(jayantic_call_confirmations_total[24h]))
sum(increase(jayantic_call_confirmations_total{result="yes"}[24h])) / sum(increase(jayantic_call_confirmations_total{result=~"yes|no|unclear"}[24h]))

# calls open now, and the call-length median
jayantic_call_active_calls
histogram_quantile(0.5, sum by (le) (rate(jayantic_call_duration_seconds_bucket[6h])))
```

## Alert ideas

These are suggestions; no rule files are part of this repo and nothing is applied to a cluster.

| Alert | Expression (sketch) | Why |
| :--- | :--- | :--- |
| First audio slow | p95 of `turn_stage_seconds{stage="first_audio"}` over 15 min above 2 s, for 10 min, with at least a few turns | The call feels laggy; look at the stage panel to find the backend. Needs a traffic guard: `sum(increase(jayantic_call_turns_total[15m])) > 5`. |
| Backend failing | `sum by (backend) (rate(jayantic_call_backend_errors_total{kind!="cancelled"}[10m])) > 0.05` for 10 min | STT, model or TTS is down or timing out. |
| Calls hit the maximum | `increase(jayantic_call_calls_ended_total{reason="max_duration"}[6h]) > 3` | A client that never hangs up (a stuck app), or the limit is too low. |
| Resumes fail | `increase(jayantic_call_calls_ended_total{reason="resume_expired"}[1h])` above `increase(jayantic_call_resumes_total[1h])` | Clients drop and do not come back: network, gateway restarts or an app bug. |
| Login trouble | `sum(increase(jayantic_call_upgrades_rejected_total{reason=~"unavailable|invalid"}[15m])) > 5` | The JWKS is unreachable or keys changed; `expired` and `no_token` alone are mostly client behaviour. |
| Token renewals refused | `increase(jayantic_call_token_renewals_total{result="refused"}[1h]) > 0` | A client cannot renew; its call will end at token expiry. |
| Tool server failing | `sum(increase(jayantic_call_tool_calls_total{outcome=~"error|timeout"}[15m])) > 3` | A tool route (shopping, notes) or its key is wrong, or the server is down. `denied` alone is the model asking for a tool the person may not use. |
| Confirmations not understood | `increase(jayantic_call_confirmations_total{result="unclear"}[24h]) > 3` | Speech-to-text mishears the answers, or users answer with more than a yes or no. |
| Service down | `up{job="jayantic-call"} == 0` | No scrape. |
