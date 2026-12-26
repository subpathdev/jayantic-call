// Package call is the domain of the call service: the types and rules of a voice call, the ports it
// needs (speech-to-text, model, text-to-speech, token validation, the client-facing Output), the
// per-call Session state machine with its turn pipeline and barge-in, and the Service that opens,
// resumes and limits calls. It knows nothing about HTTP, WebSocket, Ollama or files.
package call
