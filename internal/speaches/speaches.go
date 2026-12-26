// Package speaches implements the call domain's Transcriber and Synthesizer ports with the
// speech endpoints: Whisper in speaches (/v1/audio/transcriptions) and Piper through voice-router
// (/v1/audio/speech).
package speaches

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/upstream"
	"github.com/subpathdev/jayantic-call/internal/wav"
)

// NewTranscriber sends each finished utterance as a WAV upload. speaches has no partial
// results: stream=true only splits the answer into segments after the whole file was decoded.
func NewTranscriber(up upstream.Upstream, model string) call.Transcriber {
	return &transcriber{gw: up, model: model}
}

type transcriber struct {
	gw    upstream.Upstream
	model string
}

func (t *transcriber) Transcribe(ctx context.Context, utterance call.PCM, lang call.Language) (string, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "speech.wav")
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(wav.Encode(utterance.Rate(), utterance.Bytes())); err != nil {
		return "", err
	}
	for k, v := range map[string]string{"model": t.model, "language": lang.String(), "response_format": "json"} {
		if err := mw.WriteField(k, v); err != nil {
			return "", err
		}
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	resp, err := retryOnce(ctx, func() (*http.Response, error) {
		req, err := t.gw.NewRequest(ctx, "POST", "/v1/audio/transcriptions", bytes.NewReader(body.Bytes()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return t.gw.Do(req)
	})
	if err != nil {
		return "", fmt.Errorf("transcribe: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("transcribe: unreadable answer: %w", err)
	}
	return strings.TrimSpace(out.Text), nil
}

// retryOnce repeats an idempotent request once after a transient failure (a broken pooled
// connection, or a 502/503/504 from the gateway): the first request after a cancelled one was seen
// to fail with "EOF" in voice-router's upstream connection.
func retryOnce(ctx context.Context, do func() (*http.Response, error)) (*http.Response, error) {
	resp, err := do()
	if err == nil || !upstream.Retryable(err) {
		return resp, err
	}
	select {
	case <-ctx.Done():
		return nil, err
	case <-time.After(100 * time.Millisecond):
	}
	return do()
}

// NewSynthesizer asks voice-router (without a voice it picks one per sentence) for raw PCM at the given rate (its SAMPLE_RATE, 22050 by
// default). voice-router picks the German or English voice per sentence itself.
func NewSynthesizer(up upstream.Upstream, rate int) (call.Synthesizer, error) {
	if rate <= 0 {
		return nil, errors.New("speaches: rate must be positive")
	}
	return &synthesizer{gw: up, rate: rate}, nil
}

type synthesizer struct {
	gw   upstream.Upstream
	rate int
}

func (s *synthesizer) Synthesize(ctx context.Context, text string, _ call.Language, voice call.Voice) (call.PCM, error) {
	body := map[string]any{"model": "auto", "input": text, "response_format": "pcm"}
	if !voice.IsZero() {
		body["voice"] = voice.String()
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return call.PCM{}, err
	}
	resp, err := retryOnce(ctx, func() (*http.Response, error) {
		req, err := s.gw.NewRequest(ctx, "POST", "/v1/audio/speech", bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return s.gw.Do(req)
	})
	if err != nil {
		return call.PCM{}, fmt.Errorf("synthesize: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return call.PCM{}, fmt.Errorf("synthesize: %w", err)
	}
	return call.NewPCM(s.rate, data)
}
