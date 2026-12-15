package yandex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

const SynthesisURL = "https://tts.api.cloud.yandex.net/tts/v3/utteranceSynthesis"

// Synthesize uses the speech-only model. Its input is the complete approved
// reply, with no conversation, tools or prompt to generate a continuation.
func Synthesize(parent context.Context, endpoint, key, text string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, 6*time.Second)
	defer cancel()
	reqBody, err := json.Marshal(map[string]any{
		"text": text, "model": "livetts",
		"hints":           []map[string]string{{"voice": voice}, {"role": role}},
		"outputAudioSpec": map[string]any{"rawAudio": map[string]any{"audioEncoding": "LINEAR16_PCM", "sampleRateHertz": "44100"}},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Api-Key "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-data-logging-enabled", "false")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("clarification speech rejected")
	}

	// LiveTTS returns a stream of JSON objects. Text and audio arrive in
	// separate objects. Never play a partial answer after errors/truncation.
	body := &io.LimitedReader{R: res.Body, N: 6 << 20}
	decoder := json.NewDecoder(body)
	var pcm []byte
	for {
		var item struct {
			Result *struct {
				AudioChunk *struct{ Data []byte }
			}
			Error json.RawMessage
		}
		err = decoder.Decode(&item)
		if err == io.EOF {
			break
		}
		if err != nil || item.Result == nil || len(item.Error) != 0 {
			return nil, errors.New("invalid clarification synthesis")
		}
		if audio := item.Result.AudioChunk; audio != nil {
			if len(pcm)+len(audio.Data) > OutputRate*2*30 {
				return nil, errors.New("oversized clarification audio")
			}
			pcm = append(pcm, audio.Data...)
		}
	}
	if body.N <= 0 || len(pcm) < 12 || len(pcm)%2 != 0 {
		return nil, errors.New("incomplete clarification audio")
	}
	return pcm, nil
}
