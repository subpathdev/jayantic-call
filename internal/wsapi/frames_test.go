package wsapi

import (
	"bytes"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	b := encodeFrame(kindTTS, 258, 7, []byte{0xAA, 0xBB})
	// the layout is part of the protocol: kind u8, turn u32 big endian, sentence u16 big endian
	if want := []byte{2, 0, 0, 1, 2, 0, 7, 0xAA, 0xBB}; !bytes.Equal(b, want) {
		t.Fatalf("encoded %v, want %v", b, want)
	}
	kind, turn, sentence, payload, err := decodeFrame(b)
	if err != nil || kind != kindTTS || turn != 258 || sentence != 7 || !bytes.Equal(payload, []byte{0xAA, 0xBB}) {
		t.Errorf("decoded %d %d %d %v %v", kind, turn, sentence, payload, err)
	}
	if _, _, _, _, err := decodeFrame([]byte{1, 2}); err == nil {
		t.Error("a short frame was accepted")
	}
}

func TestDecodeClient(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		typ     string
		wantErr bool
	}{
		{"hello", `{"type":"hello","v":1,"lang":"de"}`, "hello", false},
		{"interrupt", `{"type":"interrupt","turn_id":3,"played_ms":1200}`, "interrupt", false},
		{"speech", `{"type":"speech.end","t_ms":5}`, "speech.end", false},
		{"ping", `{"type":"ping"}`, "ping", false},
		{"unknown type is not an error", `{"type":"dance"}`, "dance", false},
		{"no type", `{}`, "", true},
		{"not json", `nope`, "", true},
		{"wrong field type", `{"type":"interrupt","turn_id":"x"}`, "interrupt", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			typ, _, err := decodeClient([]byte(tt.in))
			if (err != nil) != tt.wantErr || typ != tt.typ {
				t.Errorf("got %q, %v", typ, err)
			}
		})
	}
}
