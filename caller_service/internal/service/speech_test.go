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
	"concierge/pkg/audio"
	"concierge/pkg/yandex"
	"github.com/gorilla/websocket"
)

func TestIdentityFilter(t *testing.T) {
	d := dialogue{customer: "Анна", announced: true}
	for _, line := range []string{"У меня есть бронь на завтра на двоих", "Я бронировала у вас столик.", "Отмените мою бронь."} {
		if !d.unsafe(line) {
			t.Errorf("accepted personal booking claim %q", line)
		}
	}
	for _, text := range []string{"Здравствуйте, меня зовут Анна. Хочу забронировать столик.", "МЕНЯ зовут Алёна", "Моё имя — Анна.", "Я — Анна!", "Говорит Анна.", "Это Анна, я насчёт брони.", "С вами Анна.", "Я клиентка", "У меня бронь на завтра", "Оформите на моё имя.", "Я не робот!", "Добрый день! Я Анна."} {
		if !d.unsafe(text) {
			t.Errorf("accepted %q", text)
		}
	}
	for _, text := range []string{"Добрый день! Клиент просит стол на двоих.", "Здравствуйте. Я голосовой помощник клиента.", "Бронь на имя Анна.", "Клиента зовут Анна.", "Я голосовой помощник клиента.", "Для Анны, на двоих.", "Клиент просит перенести бронь."} {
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
const good = "Здравствуйте! Клиент просит забронировать столик на имя Анна."

func simulatedTurns(w http.ResponseWriter, r *http.Request, failedRetry bool, repair string) error {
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
				ItemID  string `json:"item_id"`
				EventID string `json:"event_id"`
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
			if kind == "conversation.item.delete" {
				if m.ItemID != "blocked-assistant" || m.EventID == "" {
					return fmt.Errorf("unsafe delete target")
				}
				switch repair {
				case "confirmed":
					c.WriteJSON(map[string]string{"type": "conversation.item.deleted", "item_id": m.ItemID})
				case "rejected":
					c.WriteJSON(map[string]any{"type": "error", "error": map[string]string{"event_id": m.EventID}})
				case "timeout":
					c.WriteJSON(map[string]string{"type": "conversation.item.deleted", "item_id": "other"})
				}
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
		if text == bad && repair != "no-id" {
			c.WriteJSON(map[string]any{"type": "response.output_item.done", "item": map[string]string{"type": "message", "role": "assistant", "id": "blocked-assistant"}})
		}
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
	if repair != "no-id" {
		if e = read("conversation.item.delete", ""); e != nil {
			return e
		}
	}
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
	for _, repair := range []string{"confirmed", "rejected", "timeout", "no-id"} {
		fail := repair == "no-id"
		t.Run(repair, func(t *testing.T) {
			done := make(chan error, 1)
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { done <- simulatedTurns(w, r, fail, repair) }))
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
			// Compare every sample with the allowed turns processed separately,
			// including the filter startup. Even a tail of a rejected turn fails.
			allowed := []byte{1}
			if !fail {
				allowed = append(allowed, 2, 3)
			}
			var want []byte
			for _, mark := range allowed {
				filter := audio.NewStreamingResampler(yandex.OutputRate, 8000)
				pcm, e := filter.Resample(bytes.Repeat([]byte{mark, mark}, 3*882))
				if e != nil {
					t.Fatal(e)
				}
				want = append(want, pcm...)
			}
			if !bytes.Equal(heard, want) {
				t.Fatalf("unsafe or missing audio: heard %d, want %d bytes", len(heard), len(want))
			}
			wantFallback := 0
			if repair == "timeout" || repair == "rejected" {
				wantFallback = 1
			}
			if c.stats.DeleteFallbacks != wantFallback || c.stats.IdentityBlocks != c.stats.SpeechBlocked {
				t.Fatalf("incorrect diagnostics %#v", c.stats)
			}
			if fail {
				if err == nil || err.Error() != "role_guard" || len(transcript) != 3 || c.stats.SpeechBlocked != 2 {
					t.Fatal(reason, err, transcript)
				}
			} else if err != nil || reason != "farewell" || len(transcript) != 4 || transcript[2] != good || c.stats.RepeatedGreetings != 2 || c.stats.SpeechBlocked != 1 {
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

func TestOnlyUnheardAssistantItemCanBeRemoved(t *testing.T) {
	for _, test := range []struct {
		kind, role string
		played     bool
		want       string
	}{
		{"message", "assistant", false, "item"},
		{"message", "assistant", true, ""},
		{"message", "system", false, ""},
		{"message", "user", false, ""},
		{"function_call", "assistant", false, ""},
	} {
		var a turn
		a.speech.blocked = true
		a.speech.authorized = test.played
		var ev yandex.Event
		ev.Response.Output = []yandex.Item{{ID: "item", Type: test.kind, Role: test.role}}
		a.finish(ev)
		if a.unplayedID() != test.want {
			t.Fatal(test)
		}
		a.rememberOutput(yandex.Item{ID: "second", Type: "message", Role: "assistant"})
		if a.unplayedID() != "" {
			t.Fatal("ambiguous response cannot be deleted")
		}
	}
}

func TestRepeatedCourtesyDoesNotConsumeRetry(t *testing.T) {
	d := dialogue{announced: true, customer: "Анна"}
	var stats summary
	var heard []byte
	play := func(b []byte) error { heard = append(heard, b...); return nil }
	for _, phrase := range []string{"Добрый день! Клиент просит забронировать стол.", "Здравствуйте! На двоих, пожалуйста."} {
		var gate speechGate
		gate.audio([]byte{1, 2}, play)
		gate.check(phrase, &d, &stats, play)
		gate.audio([]byte{3, 4}, play)
		if gate.record(phrase) != phrase || gate.blocked || d.retried {
			t.Fatal("courtesy triggered role guard")
		}
	}
	if !bytes.Equal(heard, []byte{1, 2, 3, 4, 1, 2, 3, 4}) {
		t.Fatal("audio cut or omitted")
	}
}

func TestTerminalBeforeAndAfterAnswer(t *testing.T) {
	for _, tc := range []struct {
		answered           bool
		reason             string
		err                error
		kind, want, source string
	}{
		{false, "", fmt.Errorf("realtime_setup"), events.CallError, "", "realtime_setup"},
		{false, "no_answer", nil, events.CallEnded, "no_answer", ""},
		{false, "timeout", nil, events.CallEnded, "timeout", ""},
		{true, "", fmt.Errorf("role_guard"), events.CallEnded, "role_guard", "role_guard"},
		{true, "", fmt.Errorf("voice_stream"), events.CallEnded, "voice_error", "voice_stream"},
		{true, "timeout", nil, events.CallEnded, "conversation_timeout", "timeout"},
		{true, "abonent_hangup", nil, events.CallEnded, "abonent_hangup", ""},
	} {
		e := (&summary{Answered: tc.answered}).terminalEvent("test", tc.reason, tc.err)
		var p struct{ Reason, Source string }
		if e.Type != tc.kind || json.Unmarshal(e.Payload, &p) != nil || p.Reason != tc.want || p.Source != tc.source {
			t.Fatalf("%+v => %s %s", tc, e.Type, e.Payload)
		}
	}
}

func TestAmbiguousDateAndInterruptedReplyNeverHeard(t *testing.T) {
	d := dialogue{task: "Забронируй на 15.12.2026 19:00", announced: true}
	var stats summary
	var heard []byte
	play := func(b []byte) error { heard = append(heard, b...); return nil }
	var g speechGate
	g.audio([]byte{1, 2}, play)
	g.check("На 15.12, в семь вечера.", &d, &stats, play)
	g.audio([]byte{3, 4}, play)
	if !g.dateBlocked || !g.blocked || len(heard) != 0 || !strings.HasPrefix(g.record(""), "[Реплика заблокирована проверкой даты]") {
		t.Fatal("a short date can reach the line as a decimal")
	}
	var retry speechGate
	retry.audio([]byte{1, 2}, play)
	retry.check("На 15 декабря, в семь вечера.", &d, &stats, play)
	if !bytes.Equal(heard, []byte{1, 2}) || retry.blocked {
		t.Fatal("valid spoken date blocked")
	}
	early := speechGate{interrupted: true}
	if early.record("текст, который не звучал") != "" {
		t.Fatal("unheard generation became part of the call")
	}
	retry.interrupted = true
	if !strings.HasPrefix(retry.record("На 15 декабря"), "[Реплика прервана]") {
		t.Fatal("interruption not marked")
	}
}
