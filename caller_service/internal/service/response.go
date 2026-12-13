package service

import (
	"concierge/pkg/yandex"
	"encoding/json"
	"strings"
)

// Keep the rendered speech and generated text separate until response.done.
// Playout is gated on finalized text. Incomplete tool wrappers are never
// emitted to Telegram as the assistant's speech.
type turn struct {
	assistantID      string
	ambiguous        bool
	speech           speechGate
	text, transcript string
	tool             yandex.Item
	args             string
}

func (t *turn) addText(ev yandex.Event) {
	dst := &t.text
	if strings.Contains(ev.Type, "audio_transcript") {
		dst = &t.transcript
	}
	if strings.HasSuffix(ev.Type, ".done") {
		value := ev.Text
		if ev.Transcript != "" {
			value = ev.Transcript
		}
		if value != "" {
			*dst = value
		}
		return
	}
	if *dst != "" && strings.HasPrefix(ev.Delta, *dst) && (len(ev.Delta) > len(*dst) || len(*dst) > 12) {
		*dst = ev.Delta
	} else {
		*dst += ev.Delta
	}
}
func spokenText(raw string) string {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "{") {
		var wrapper struct{ Action, Text string }
		if json.Unmarshal([]byte(text), &wrapper) != nil || wrapper.Action != "answer" {
			return ""
		}
		text = strings.TrimSpace(wrapper.Text)
	}
	if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") || strings.HasPrefix(text, "```") {
		return ""
	}
	return text
}

func (t *turn) finish(event yandex.Event) string {
	var fallbackText, fallbackTranscript string
	for _, item := range event.Response.Output {
		t.rememberOutput(item)
		if item.Type == "function_call" {
			t.tool = item
			continue
		}
		for _, part := range item.Content {
			fallbackTranscript += part.Transcript
			fallbackText += part.Text
		}
	}
	for _, candidate := range []string{fallbackTranscript, t.transcript, fallbackText, t.text} {
		if spoken := spokenText(candidate); spoken != "" {
			return spoken
		}
	}
	return ""
}

// Only a single, identified assistant message from this response is eligible.
// Never infer its identity from ASR events, function calls or previous turns.
func (t *turn) rememberOutput(item yandex.Item) {
	if item.Type != "message" || item.Role != "assistant" || item.ID == "" || (t.assistantID != "" && t.assistantID != item.ID) {
		t.ambiguous = true
		return
	}
	t.assistantID = item.ID
}
func (t *turn) unplayedID() string {
	if t.ambiguous || t.speech.authorized || !t.speech.blocked || t.speech.interrupted {
		return ""
	}
	return t.assistantID
}
