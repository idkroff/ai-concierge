package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"concierge/internal/events"
	"concierge/internal/models"
	"concierge/pkg/asterisk"
	"concierge/pkg/yandex"
	"github.com/gorilla/websocket"
)

func TestIdentityFilter(t *testing.T) {
	d := dialogue{customer: "Анна", announced: true}
	for _, text := range []string{"Здравствуйте, меня зовут Анна. Хочу забронировать столик.", "МЕНЯ зовут Алёна", "Моё имя — Анна.", "Я — Анна!", "Говорит Анна.", "Это Анна, я насчёт брони.", "С вами Анна.", "Я клиентка", "У меня бронь на завтра", "Оформите на моё имя.", "Я не робот!", "Добрый день! Клиент просит стол на двоих."} {
		if !d.unsafe(text) {
			t.Errorf("accepted %q", text)
		}
	}
	for _, text := range []string{"Бронь на имя Анна.", "Клиента зовут Анна.", "Я голосовой помощник клиента.", "Для Анны, на двоих.", "Клиент просит перенести бронь."} {
		if d.unsafe(text) {
			t.Errorf("refused %q", text)
		}
	}
}

func TestHoldUntilReviewedThenStream(t *testing.T) {
	var gate speechGate
	var d dialogue
	var stats summary
	var played []byte
	play := func(b []byte) error { played = append(played, b...); return nil }
	gate.audio([]byte{1, 2}, play)
	gate.audio([]byte{3, 4}, play)
	if len(played) != 0 {
		t.Fatal("unreviewed audio escaped")
	}
	gate.since = time.Now().Add(-75 * time.Millisecond)
	gate.check("Здравствуйте! Я голосовой помощник клиента.", &d, &stats, play)
	if len(played) != 4 || stats.MaxAudioHoldMS < 75 {
		t.Fatal("approved speech was not immediately released")
	}
	gate.audio([]byte{5, 6}, play)
	if !bytes.Equal(played, []byte{1, 2, 3, 4, 5, 6}) {
		t.Fatal("missing or reordered audio")
	}
}

type transcriptSink []string

func (s *transcriptSink) Emit(e events.Event) {
	if e.Type != events.YandexTextDelta {
		return
	}
	var p struct{ Text string }
	json.Unmarshal(e.Payload, &p)
	*s = append(*s, p.Text)
}

const first = "Здравствуйте! Я голосовой помощник клиента."
const bad = "Здравствуйте, меня зовут Анна. Хочу забронировать столик."
const good = "Клиент просит забронировать столик на имя Анна."

func simulatedTurns(w http.ResponseWriter, r *http.Request, failedRetry bool) error {
	var up websocket.Upgrader
	c, e := up.Upgrade(w, r, nil)
	if e != nil {
		return e
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(4 * time.Second))
	send := func(kind string) { c.WriteJSON(map[string]string{"type": kind}) }
	read := func(kind, required string) error {
		for {
			var m struct {
				Type    string
				Session struct{ Instructions string }
			}
			if err := c.ReadJSON(&m); err != nil {
				return err
			}
			if m.Type == "input_audio_buffer.append" {
				continue
			}
			if m.Type != kind || !strings.Contains(m.Session.Instructions, required) {
				return fmt.Errorf("unexpected event: %s", m.Type)
			}
			if required == "Бронь на имя Анна" && strings.Contains(m.Session.Instructions, "Сформулируй реплику заново") {
				return fmt.Errorf("correction not cleared")
			}
			if required != "Здравствуйте" && strings.Contains(m.Session.Instructions, "Здравствуйте") {
				return fmt.Errorf("repeated greeting in continuation prompt")
			}
			return nil
		}
	}
	speak := func(text string, sample byte) {
		send("response.created")
		pcm := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{sample, sample}, 882))
		// Reproduce both the observed text+transcript path and a peer
		// returning only final audio transcripts. Audio can arrive first.
		c.WriteJSON(map[string]string{"type": "response.output_audio.delta", "delta": pcm})
		if failedRetry {
			c.WriteJSON(map[string]string{"type": "response.output_audio_transcript.delta", "delta": text})
		} else {
			words := strings.SplitN(text, " ", 2)
			c.WriteJSON(map[string]string{"type": "response.output_text.delta", "delta": words[0] + " "})
			c.WriteJSON(map[string]string{"type": "response.output_text.delta", "delta": words[1]})
			c.WriteJSON(map[string]string{"type": "response.output_text.done", "text": text})
		}
		c.WriteJSON(map[string]string{"type": "response.output_audio.delta", "delta": pcm})
		c.WriteJSON(map[string]string{"type": "response.output_audio_transcript.done", "transcript": text})
		c.WriteJSON(map[string]string{"type": "response.output_audio.delta", "delta": pcm})
		send("response.done")
	}
	send("session.created")
	if e = read("session.update", "Здравствуйте"); e != nil {
		return e
	}
	send("session.updated")
	if e = read("response.create", ""); e != nil {
		return e
	}
	speak(first, 1)
	if e = read("session.update", "Бронь на имя Анна"); e != nil {
		return e
	}
	send("session.updated")
	speak(bad, 5)
	if e = read("session.update", "Сформулируй реплику заново"); e != nil {
		return e
	}
	send("session.updated")
	if e = read("response.create", ""); e != nil {
		return e
	}
	if failedRetry {
		speak("Я Анна.", 7)
	} else {
		speak(good, 2)
		if e = read("session.update", "Бронь на имя Анна"); e != nil {
			return e
		}
		send("session.updated")
		speak("Спасибо, до свидания!", 3)
	}
	for {
		var m struct{ Type string }
		if e = c.ReadJSON(&m); e != nil {
			return nil
		}
		if m.Type == "response.create" {
			return fmt.Errorf("unbounded retry")
		}
	}
}

func TestHeldAudioRetryAndTranscript(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("secondFailure=%v", fail), func(t *testing.T) {
			done := make(chan error, 1)
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { done <- simulatedTurns(w, r, fail) }))
			defer peer.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var transcript transcriptSink
			task := "Бронь на двоих.\nИмя клиента для оформления: Анна."
			c := Call{stats: &summary{Events: map[string]int{}}, Emitter: &transcript, Task: task}
			ai, err := yandex.Connect(ctx, "ws"+strings.TrimPrefix(peer.URL, "http"), "test", "demo", models.BuildInstructions(time.Now(), false, task), false)
			if err != nil {
				t.Fatal(err)
			}
			defer ai.Close()
			session := &asterisk.Session{Drained: make(chan struct{})}
			var heard []byte
			play := func(b []byte) error {
				if b == nil {
					close(session.Drained)
				}
				heard = append(heard, b...)
				return nil
			}
			if err = ai.Respond(); err != nil {
				t.Fatal(err)
			}
			reason, err := converse(ctx, c, session, ai, play)
			ai.Close()
			if e := <-done; e != nil {
				t.Fatal(e)
			}
			if len(transcript) < 2 || !strings.Contains(transcript[1], bad) || !strings.Contains(transcript[1], "заблокирована") {
				t.Fatal(transcript)
			}
			if bytes.Contains(heard, []byte{5, 5}) || bytes.Contains(heard, []byte{7, 7}) || !bytes.Contains(heard, []byte{1, 1}) {
				t.Fatal("unsafe or missing audio")
			}
			if fail {
				if err == nil || err.Error() != "role_guard" || len(transcript) != 3 || c.stats.SpeechBlocked != 2 {
					t.Fatal(reason, err, transcript)
				}
			} else if err != nil || reason != "farewell" || len(transcript) != 4 || transcript[2] != good || !bytes.Contains(heard, []byte{2, 2}) || c.stats.SpeechBlocked != 1 {
				t.Fatal(reason, err, transcript)
			}
			report := c.stats.report(time.Now(), reason, err)
			for _, forbidden := range []string{"Анна", "заблокирована", "Здравствуйте", "реплика"} {
				if bytes.Contains(report, []byte(forbidden)) {
					t.Fatalf("sensitive content in metrics: %q", forbidden)
				}
			}
		})
	}
}
