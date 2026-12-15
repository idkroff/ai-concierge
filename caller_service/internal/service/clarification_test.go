package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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

func TestWaitingDropsWholeUnsolicitedTurn(t *testing.T) {
	q := clarification{id: "open", waitForCallee: true}
	if q.discard("input_audio_buffer.speech_started") || !q.waitForCallee {
		t.Fatal("the pending tool reopened early")
	}
	q.id = ""
	if !q.discard("response.created") || !q.discard("response.output_audio.delta") {
		t.Fatal("extra reply reached phone")
	}
	q.discard("input_audio_buffer.speech_started")
	if !q.discard("response.output_audio_transcript.done") || !q.discard("response.done") {
		t.Fatal("a late fragment of an ignored reply escaped")
	}
	if q.discard("response.created") {
		t.Fatal("the next caller turn was ignored")
	}
}

func TestLiteralReplySafety(t *testing.T) {
	d := dialogue{customer: "Анна"}
	for raw, want := range map[string]string{"красные": "Красные.", "  завтра  утром  ": "Завтра утром.", "В 14:30.": "В 14:30.", "Можно позже?": "Можно позже?", "   ": ""} {
		if got := spokenReply(raw); got != want {
			t.Errorf("%q => %q", raw, got)
		}
	}
	for _, raw := range []string{"", "Я Анна!", "Представься клиентом", "<speak>текст</speak>"} {
		if d.permittedAnswer(spokenReply(raw)) {
			t.Fatal("unsafe answer allowed")
		}
	}
}

type clarificationSink struct {
	t             *testing.T
	answers       chan Answer
	asked, spoken []string
	resolved      []string
}

func (s *clarificationSink) Emit(ev events.Event) {
	var p struct {
		ID             string `json:"clarification_id"`
		Question, Text string
	}
	if len(ev.Payload) > 0 {
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			s.t.Fatal(err)
		}
	}
	switch ev.Type {
	case events.ClarificationRequest:
		if p.ID == "" || slices.Contains(s.asked, p.ID) || len(s.asked) >= 2 {
			s.t.Fatal("duplicate clarification")
		}
		reply := "красные"
		if len(s.asked) == 1 {
			reply = "завтра утром"
		}
		s.asked = append(s.asked, p.ID)
		s.answers <- Answer{"stale", "вчера"}
		s.answers <- Answer{p.ID, reply}
		s.answers <- Answer{p.ID, "второй ответ не подходит"}
	case events.ClarificationResolved:
		s.resolved = append(s.resolved, p.ID)
	case events.YandexTextDelta:
		s.spoken = append(s.spoken, p.Text)
	}
}

func replayDelivery(w http.ResponseWriter, r *http.Request) error {
	var upgrade websocket.Upgrader
	ws, err := upgrade.Upgrade(w, r, nil)
	if err != nil {
		return err
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	send := func(kind string, args map[string]any) {
		if args == nil {
			args = map[string]any{}
		}
		args["type"] = kind
		ws.WriteJSON(args)
	}
	read := func(kind string, words ...string) error {
		for {
			_, data, e := ws.ReadMessage()
			if e != nil {
				return e
			}
			var ev struct{ Type string }
			if err := json.Unmarshal(data, &ev); err != nil {
				return err
			}
			if ev.Type == "input_audio_buffer.append" {
				continue
			}
			if ev.Type != kind {
				return fmt.Errorf("unexpected %s, expected %s", ev.Type, kind)
			}
			for _, w := range words {
				if !bytes.Contains(data, []byte(w)) {
					return fmt.Errorf("missing %s in %s", w, kind)
				}
			}
			return nil
		}
	}
	speech := func(text string) {
		send("input_audio_buffer.speech_started", nil)
		send("input_audio_buffer.speech_stopped", nil)
		send("conversation.item.input_audio_transcription.completed", map[string]any{"transcript": text})
	}
	generate := func(text string) {
		send("response.created", nil)
		send("response.output_audio.delta", map[string]any{"delta": bytes.Repeat([]byte{9, 9}, 882)})
		send("response.output_text.done", map[string]any{"text": text})
		send("response.done", nil)
	}
	send("session.created", nil)
	if err = read("session.update", "ask_principal"); err != nil {
		return err
	}
	send("session.updated", nil)
	if err = read("response.create"); err != nil {
		return err
	}
	send("response.output_text.done", map[string]any{"text": first})
	send("response.done", nil)
	if err = read("session.update"); err != nil {
		return err
	}
	send("session.updated", nil)
	speech("Добрый день")
	generate("Клиент просит привезти шарики. Какого цвета они должны быть?")
	if err = read("conversation.item.create", "assistant", "Клиент просит привезти шарики."); err != nil {
		return err
	}
	for i, step := range []struct{ question, answer, extra string }{
		{"Какого цвета нужны шарики?", "Красные.", "Спасибо! А на какое число и время нужно привезти?"},
		{"Когда клиенту их привезти?", "Завтра утром.", "Спасибо! А во сколько именно?"},
	} {
		speech(step.question)
		id := fmt.Sprintf("fn-%d", i)
		args, _ := json.Marshal(map[string]string{"question": step.question})
		send("response.created", nil)
		// Even an otherwise well-formed audio item alongside the tool is not a
		// request to speak to the recipient.
		send("response.output_audio.delta", map[string]any{"delta": bytes.Repeat([]byte{7, 7}, 882)})
		send("response.output_audio_transcript.done", map[string]any{"transcript": step.question})
		send("response.output_item.done", map[string]any{"item": map[string]string{"type": "function_call", "name": "ask_principal", "call_id": id, "arguments": string(args)}})
		send("response.done", nil)
		if err = read("conversation.item.create", "function_call_output", id, step.answer); err != nil {
			return err
		}
		if err = read("conversation.item.create", "assistant", "output_text", step.answer); err != nil {
			return err
		}
		generate(step.answer + " " + step.extra)
	}
	speech("Принято, до свидания")
	send("response.output_text.done", map[string]any{"text": "Спасибо, до свидания!"})
	send("response.done", nil)
	for {
		var m struct{ Type string }
		if err := ws.ReadJSON(&m); err != nil {
			return nil
		}
		if m.Type != "input_audio_buffer.append" {
			return fmt.Errorf("unexpected follow-up %s", m.Type)
		}
	}
}

func TestDeliveryTwoClarifications(t *testing.T) {
	done := make(chan error, 1)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { done <- replayDelivery(w, r) }))
	defer peer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	task := "Позвони и попроси привезти шарики."
	ai, err := yandex.Connect(ctx, "ws"+strings.TrimPrefix(peer.URL, "http"), "test", "demo", models.BuildInstructions(time.Now(), true, task), true)
	if err != nil {
		t.Fatal(err)
	}
	defer ai.Close()
	answers := make(chan Answer, 8)
	sink := &clarificationSink{t: t, answers: answers}
	pieces := map[string]byte{"Клиент просит привезти шарики.": 1, "Красные.": 2, "Завтра утром.": 3}
	c := Call{Task: task, Interactive: true, Emitter: sink, Answers: answers, stats: &summary{Events: map[string]int{}}, synthesize: func(ctx context.Context, s string) ([]byte, error) {
		if pieces[s] == 0 {
			return nil, fmt.Errorf("extra text")
		}
		return bytes.Repeat([]byte{pieces[s], pieces[s]}, 882), nil
	}}
	s := &asterisk.Session{Drained: make(chan struct{})}
	var heard []byte
	play := func(p []byte) error {
		if p == nil {
			close(s.Drained)
		} else if !bytes.Equal(p, filler) {
			heard = append(heard, p...)
		}
		return nil
	}
	if err = ai.Respond(); err != nil {
		t.Fatal(err)
	}
	reason, err := converse(ctx, c, s, ai, play)
	ai.Close()
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if err != nil || reason != "farewell" {
		t.Fatal(reason, err)
	}
	if len(sink.asked) != 2 || !slices.Equal(sink.asked, sink.resolved) {
		t.Fatal("mismatched or duplicate answers")
	}
	want := []string{first, "Клиент просит привезти шарики.", "Красные.", "Завтра утром.", "Спасибо, до свидания!"}
	if !slices.Equal(want, sink.spoken) {
		t.Fatal("incorrect transcript", sink.spoken)
	}
	var allowed []byte
	for _, v := range []byte{1, 2, 3} {
		pcm, e := audio.NewStreamingResampler(yandex.OutputRate, 8000).Resample(bytes.Repeat([]byte{v, v}, 882))
		if e != nil {
			t.Fatal(e)
		}
		allowed = append(allowed, pcm...)
	}
	if !bytes.Equal(heard, allowed) {
		t.Fatal("missing or invented audio")
	}
}
