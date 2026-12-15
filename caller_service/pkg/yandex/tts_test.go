package yandex

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSpeechOnlyChunks(t *testing.T) {
	chunk := bytes.Repeat([]byte{0x30, 0x33}, 10)
	block := fmt.Sprintf(`{"result":{"audioChunk":{"data":"%s"}}}`, base64.StdEncoding.EncodeToString(chunk))
	metadata := `{"result":{"audioChunk":null,"textChunk":{"text":"Тест"}}}`
	for _, tc := range []struct {
		name, body string
		code       int
		want       []byte
	}{
		{"multiple", block + metadata + block, 200, bytes.Repeat(chunk, 2)},
		{"missing", metadata, 200, nil},
		{"truncated", block + `{"result":`, 200, nil},
		{"error-after-first-chunk", block + `{"error":{"message":"private"}}`, 200, nil},
		{"bad-base64", `{"result":{"audioChunk":{"data":"//?"}}}`, 200, nil},
		{"provider-outage", block, 503, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.code); fmt.Fprint(w, tc.body) }))
			defer peer.Close()
			got, err := Synthesize(t.Context(), peer.URL, "synthetic", "тест")
			if (err == nil) != (tc.want != nil) || !bytes.Equal(got, tc.want) {
				t.Fatalf("incorrect synthesis outcome: %d bytes, error %v", len(got), err)
			}
		})
	}
}

func TestSpeechOnlyStopsWithCall(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	pcm, err := Synthesize(ctx, "http://127.0.0.1:0", "synthetic", "тест")
	if err == nil || len(pcm) > 0 {
		t.Fatal("cancelled call produced speech")
	}
}
