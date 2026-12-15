package service

import (
	"encoding/json"
	"fmt"
	"time"

	"concierge/pkg/asterisk"
	"concierge/pkg/audio"
)

// Only allow-listed labels and aggregate counters leave the call. Unknown
// server event names and raw errors can contain identifiers or user data.
type summary struct {
	asterisk.DialOutcome
	Answered          bool           `json:"answered"`
	RepeatedGreetings int            `json:"repeated_greetings"`
	IdentityBlocks    int            `json:"identity_blocks"`
	DateBlocks        int            `json:"date_blocks"`
	DeleteFallbacks   int            `json:"history_repair_fallbacks"`
	SpeechBlocked     int            `json:"speech_blocked"`
	MaxAudioHoldMS    int64          `json:"max_audio_hold_ms"`
	Kind              string         `json:"kind"`
	Result            string         `json:"result"`
	DurationMS        int64          `json:"duration_ms"`
	InputTurns        int            `json:"input_turns"`
	OutputTurns       int            `json:"output_turns"`
	SilenceFrames     int            `json:"padded_frames"`
	FromPBX           audio.Levels   `json:"from_asterisk_8k"`
	ToAI              audio.Levels   `json:"to_realtime_24k"`
	FromAI            audio.Levels   `json:"from_realtime_44k1"`
	ToPBX             audio.Levels   `json:"to_asterisk_8k"`
	Events            map[string]int `json:"events"`
	uplink, downlink  audio.Meter
	session           *asterisk.Session
}

func (m *summary) event(kind string) {
	switch kind {
	case "input_audio_buffer.speech_started", "input_audio_buffer.speech_stopped", "input_audio_buffer.committed",
		"conversation.item.input_audio_transcription.delta", "conversation.item.input_audio_transcription.completed",
		"conversation.item.input_audio_transcription.failed", "response.output_text.delta", "response.output_text.done",
		"response.output_audio.delta", "response.output_audio.done", "response.output_audio_transcript.delta",
		"response.output_audio_transcript.done", "response.function_call_arguments.done", "response.output_item.done",
		"conversation.item.deleted", "response.created", "response.done", "session.updated", "error":
	default:
		kind = "other"
	}
	m.Events[kind]++
}
func (m *summary) report(start time.Time, reason string, err error) []byte {
	m.Kind = "voice_summary"
	m.DurationMS = time.Since(start).Milliseconds()
	m.Result = "error"
	if err == nil {
		switch reason {
		case "farewell", "abonent_hangup", "timeout", "cancelled", "no_answer", "audiosocket_timeout":
			m.Result = reason
		}
	} else {
		switch err.Error() {
		case "realtime_setup", "asterisk", "realtime", "greeting", "voice_stream", "invalid_question", "input_overrun", "role_guard", "speech_format", "instructions_update", "clarification_audio":
			m.Result = err.Error()
		}
	}
	if m.session != nil {
		m.FromPBX = m.session.Received.Levels()
		m.ToPBX = m.session.Sent.Levels()
	}
	m.ToAI = m.uplink.Levels()
	m.FromAI = m.downlink.Levels()
	b, _ := json.Marshal(m)
	return b
}
func (m *summary) log(start time.Time, reason string, err error) {
	fmt.Println(string(m.report(start, reason, err)))
}
