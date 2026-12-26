// Package wsapi is the WebSocket transport of the call service. It owns the wire types (JSON
// control messages and binary audio frames, documented in docs/protocol.md) and maps them to and
// from the call domain; it depends only on the domain's interfaces.
package wsapi

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
)

// Subprotocol is the WebSocket subprotocol a client must offer.
const Subprotocol = "jayantic.call.v1"

// ProtocolVersion is the "v" of the hello message.
const ProtocolVersion = 1

// Application close codes (WebSocket close codes 4000 to 4999).
const (
	CloseNormal         = 1000
	CloseGoingAway      = 1001 // server shutdown
	CloseProtocol       = 4400 // malformed or unexpected message
	CloseUnauthorized   = 4401 // token invalid or expired and not renewed
	CloseForbidden      = 4403 // person not allowed
	CloseSessionUnknown = 4404 // nothing to resume
	CloseHelloTimeout   = 4408 // no hello within 10 s
	CloseReplaced       = 4409 // another connection took the call over, or the person started a new call
	CloseMaxDuration    = 4410 // maximum call duration reached
	CloseIdle           = 4411 // ended after silence
	CloseTooFast        = 4429 // too many frames per second
	CloseInternal       = 4500
	CloseBusy           = 4503 // the service holds too many calls
)

// Frame kinds of the binary messages.
const (
	kindMic byte = 1 // client to server: microphone PCM
	kindTTS byte = 2 // server to client: speech PCM
)

const frameHeader = 7 // kind u8, turn u32 BE, sentence u16 BE

// encodeFrame builds a binary message.
func encodeFrame(kind byte, turn uint32, sentence uint16, payload []byte) []byte {
	b := make([]byte, frameHeader+len(payload))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:], turn)
	binary.BigEndian.PutUint16(b[5:], sentence)
	copy(b[frameHeader:], payload)
	return b
}

// decodeFrame splits a binary message.
func decodeFrame(b []byte) (kind byte, turn uint32, sentence uint16, payload []byte, err error) {
	if len(b) < frameHeader {
		return 0, 0, 0, nil, errors.New("binary frame shorter than its header")
	}
	return b[0], binary.BigEndian.Uint32(b[1:]), binary.BigEndian.Uint16(b[5:]), b[frameHeader:], nil
}

// --- client to server ---

type clientEnvelope struct {
	Type string `json:"type"`
}

type clientInfo struct {
	Platform string `json:"platform"`
	Version  string `json:"version"`
}

type audioIn struct {
	Codec   string `json:"codec"`
	Rate    int    `json:"rate"`
	FrameMS int    `json:"frame_ms"`
}

type helloMsg struct {
	V         int        `json:"v"`
	Client    clientInfo `json:"client"`
	Lang      string     `json:"lang"`
	Voice     string     `json:"voice"`
	AudioIn   audioIn    `json:"audio_in"`
	SessionID string     `json:"session_id"`
	LastTurn  uint32     `json:"last_turn_id"`
}

type speechMsg struct {
	TMS int64 `json:"t_ms"`
	// HangoverMS (speech.end only, optional) is how long the client's endpointer waited after the last
	// voiced frame before it sent speech.end.
	HangoverMS int64 `json:"hangover_ms"`
}

type interruptMsg struct {
	TurnID   uint32 `json:"turn_id"`
	PlayedMS int64  `json:"played_ms"`
}

type tokenMsg struct {
	AccessToken string `json:"access_token"`
}

// decodeClient parses a text message of the client into one of the message structs above.
func decodeClient(data []byte) (typ string, msg any, err error) {
	var env clientEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return "", nil, fmt.Errorf("not JSON: %w", err)
	}
	switch env.Type {
	case "hello":
		msg = &helloMsg{}
	case "speech.start", "speech.end":
		msg = &speechMsg{}
	case "interrupt":
		msg = &interruptMsg{}
	case "token":
		msg = &tokenMsg{}
	case "speech.cancel", "confirm", "ping", "bye":
		return env.Type, nil, nil
	case "":
		return "", nil, errors.New("message has no type")
	default:
		return env.Type, nil, nil // unknown types are reported to the client, not fatal
	}
	if err := json.Unmarshal(data, msg); err != nil {
		return env.Type, nil, fmt.Errorf("bad %s message: %w", env.Type, err)
	}
	return env.Type, msg, nil
}

// --- server to client ---

type audioOut struct {
	Codec   string `json:"codec"`
	Rate    int    `json:"rate"`
	FrameMS int    `json:"frame_ms"`
}

type limits struct {
	MaxCallS      int `json:"max_call_s"`
	ResumeWindowS int `json:"resume_window_s"`
}

type readyMsg struct {
	Type       string   `json:"type"`
	SessionID  string   `json:"session_id"`
	Resumed    bool     `json:"resumed"`
	LastTurnID uint32   `json:"last_turn_id"`
	AudioOut   audioOut `json:"audio_out"`
	Limits     limits   `json:"limits"`
	TokenInS   int      `json:"token_expires_in_s"`
}

type stateMsg struct {
	Type  string `json:"type"`
	State string `json:"state"`
}

type transcriptMsg struct {
	Type   string `json:"type"`
	TurnID uint32 `json:"turn_id"`
	Text   string `json:"text"`
}

type replyTextMsg struct {
	Type     string `json:"type"`
	TurnID   uint32 `json:"turn_id"`
	Sentence int    `json:"sentence"`
	Text     string `json:"text"`
}

type audioStartMsg struct {
	Type       string `json:"type"`
	TurnID     uint32 `json:"turn_id"`
	Sentence   int    `json:"sentence"`
	Rate       int    `json:"rate"`
	DurationMS int64  `json:"duration_ms"`
}

type audioEndMsg struct {
	Type     string `json:"type"`
	TurnID   uint32 `json:"turn_id"`
	Sentence int    `json:"sentence"`
}

type turnMsg struct {
	Type   string `json:"type"`
	TurnID uint32 `json:"turn_id"`
}

type tokenExpiringMsg struct {
	Type string `json:"type"`
	InS  int    `json:"in_s"`
}

type tokenOKMsg struct {
	Type       string `json:"type"`
	ExpiresInS int    `json:"expires_in_s"`
}

type errorMsg struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Fatal   bool   `json:"fatal"`
}

type byeMsg struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

type simpleMsg struct {
	Type string `json:"type"`
}

// toolMsg tells the client what a tool call does. It never holds arguments or results.
type toolMsg struct {
	Type     string `json:"type"`
	TurnID   uint32 `json:"turn_id"`
	Name     string `json:"name"`
	Phase    string `json:"phase"`
	ExpiresS int    `json:"expires_s,omitempty"`
}
