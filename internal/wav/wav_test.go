package wav

import (
	"bytes"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	pcm := []byte{1, 0, 2, 0, 3, 0}
	rate, got, err := Decode(Encode(16000, pcm))
	if err != nil || rate != 16000 || !bytes.Equal(got, pcm) {
		t.Fatalf("rate %d, data %v, err %v", rate, got, err)
	}
}

func TestDecodeRejects(t *testing.T) {
	stereo := Encode(16000, []byte{0, 0})
	stereo[22] = 2
	tests := map[string][]byte{"garbage": []byte("hello world, not a wav"), "stereo": stereo, "empty": nil}
	for name, in := range tests {
		if _, _, err := Decode(in); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
