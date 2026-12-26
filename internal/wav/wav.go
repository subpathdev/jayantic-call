// Package wav reads and writes the small subset of WAV files this program needs:
// 16-bit PCM, mono.
package wav

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Decode returns the sample rate and the s16le data of a mono 16-bit PCM WAV file.
func Decode(b []byte) (rate int, pcm []byte, err error) {
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return 0, nil, errors.New("wav: not a RIFF/WAVE file")
	}
	pos := 12
	haveFmt := false
	for pos+8 <= len(b) {
		id := string(b[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(b[pos+4 : pos+8]))
		body := pos + 8
		end := body + size
		if end > len(b) || size < 0 {
			end = len(b) // streamed files may carry a bogus size
		}
		switch id {
		case "fmt ":
			if end-body < 16 {
				return 0, nil, errors.New("wav: short fmt chunk")
			}
			tag := binary.LittleEndian.Uint16(b[body:])
			ch := binary.LittleEndian.Uint16(b[body+2:])
			rate = int(binary.LittleEndian.Uint32(b[body+4:]))
			bits := binary.LittleEndian.Uint16(b[body+14:])
			if tag != 1 || ch != 1 || bits != 16 {
				return 0, nil, fmt.Errorf("wav: need 16-bit mono PCM, got tag %d, %d channels, %d bits (convert with: ffmpeg -i in -ar 16000 -ac 1 -sample_fmt s16 out.wav)", tag, ch, bits)
			}
			haveFmt = true
		case "data":
			if !haveFmt {
				return 0, nil, errors.New("wav: data before fmt")
			}
			return rate, b[body:end], nil
		}
		pos = end + size%2
	}
	return 0, nil, errors.New("wav: no data chunk")
}

// Encode wraps s16le mono data in a WAV header.
func Encode(rate int, pcm []byte) []byte {
	out := make([]byte, 44+len(pcm))
	copy(out[0:], "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(36+len(pcm)))
	copy(out[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(out[16:], 16)
	binary.LittleEndian.PutUint16(out[20:], 1)
	binary.LittleEndian.PutUint16(out[22:], 1)
	binary.LittleEndian.PutUint32(out[24:], uint32(rate))
	binary.LittleEndian.PutUint32(out[28:], uint32(rate*2))
	binary.LittleEndian.PutUint16(out[32:], 2)
	binary.LittleEndian.PutUint16(out[34:], 16)
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(len(pcm)))
	copy(out[44:], pcm)
	return out
}
