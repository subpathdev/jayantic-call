# Architecture

```mermaid
flowchart LR
    client["Client"] <-->|WebSocket| wsapi["internal/wsapi"]
    wsapi --> call["internal/call<br/>session, turns, barge-in, tools"]
    call -->|Transcriber, Synthesizer| speech["internal/speaches"]
    call -->|Chat| llm["internal/ollama"]
    call -->|TokenValidator| auth["internal/jwtauth"]
    call -->|ToolBackend| mcp["internal/mcpclient"] --> tools["Tool servers"]
```

## One turn

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Call service
    participant B as Speech and model backends
    C->>S: speech frames, speech.end
    S->>B: transcribe
    S->>B: stream the answer
    loop per sentence
        S->>B: synthesise
        S-->>C: audio, paced
    end
    C->>S: interrupt (what was played)
    S->>B: cancel, keep only what was heard
```

The domain knows nothing about WebSocket, MCP or the backends; the package table is under **Code layout** in the [README](https://github.com/subpathdev/jayantic-call/blob/main/README.md). Audio and transcripts are never logged or stored.
