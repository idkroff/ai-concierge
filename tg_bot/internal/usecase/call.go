package usecase

import (
	"context"
	"encoding/json"

	"tg_bot/internal/domain/entity"
)

type CallerClient interface {
	Parse(ctx context.Context, text string) (*entity.ParsedCall, error)
	StartCall(ctx context.Context, requestID, phoneNumber, text string, interactive bool) (callID string, events <-chan entity.CallEvent, respond func(clarificationID, answer string) error, err error)
}

type TranscriptRole = string

const (
	RoleSystem TranscriptRole = "system"
	RoleAgent  TranscriptRole = "agent"
	RoleCallee TranscriptRole = "callee"
)

type TranscriptEntry = entity.TranscriptEntry

type CallUpdate struct {
	Transcript      []TranscriptEntry
	AgentStreaming  string
	AbonentSpeaking bool
	Ended           bool
	EndReason       string
	DialStatus      string
	Error           string

	ClarificationID       string
	ClarificationQuestion string
	Notice                string
}

// watchEvents преобразует поток сырых событий в поток обновлений состояния звонка.
func watchEvents(events <-chan entity.CallEvent) <-chan CallUpdate {
	ch := make(chan CallUpdate, 8)
	go func() {
		defer close(ch)

		var transcript []TranscriptEntry
		var agentText string
		abonentSpeaking := false
		var dialStatus string

		send := func(ended bool, endReason, errMsg string) {
			snap := make([]TranscriptEntry, len(transcript))
			copy(snap, transcript)
			ch <- CallUpdate{
				Transcript:      snap,
				AgentStreaming:  agentText,
				AbonentSpeaking: abonentSpeaking,
				Ended:           ended,
				EndReason:       endReason,
				DialStatus:      dialStatus,
				Error:           errMsg,
			}
		}

		for ev := range events {
			switch ev.Type {
			case "asterisk.audiosocket_ready":
				transcript = append(transcript, TranscriptEntry{Role: RoleSystem, Text: "абонент ответил"})
				send(false, "", "")

			case "yandex.input_transcript":
				var p struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				if p.Text != "" {
					transcript = append(transcript, TranscriptEntry{Role: RoleCallee, Text: p.Text})
					abonentSpeaking = false
					send(false, "", "")
				}

			case "yandex.speech_started":
				abonentSpeaking = true
				send(false, "", "")

			case "yandex.speech_stopped":
				abonentSpeaking = false

			case "yandex.text_delta":
				var p struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				agentText += p.Text

			case "yandex.response_done":
				if agentText != "" {
					transcript = append(transcript, TranscriptEntry{Role: RoleAgent, Text: agentText})
					agentText = ""
					abonentSpeaking = false
					send(false, "", "")
				}

			case "clarification.request":
				var p struct {
					ClarificationID string `json:"clarification_id"`
					Question        string `json:"question"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				snap := make([]TranscriptEntry, len(transcript))
				copy(snap, transcript)
				ch <- CallUpdate{
					Transcript:            snap,
					AgentStreaming:        agentText,
					ClarificationID:       p.ClarificationID,
					ClarificationQuestion: p.Question,
				}

			case "clarification.timeout":
				snap := make([]TranscriptEntry, len(transcript))
				copy(snap, transcript)
				ch <- CallUpdate{
					Transcript:     snap,
					AgentStreaming: agentText,
					Notice:         "⌛ Время на уточнение истекло — продолжаю звонок.",
				}

			case "call.ended":
				var p struct {
					Reason string `json:"reason"`
					Status string `json:"dial_status"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				if p.Reason == "no_answer" || p.Reason == "audiosocket_timeout" {
					switch p.Status {
					case "ringing", "busy", "rejected", "unavailable", "progress":
						dialStatus = p.Status
					default:
						dialStatus = "unknown"
					}
				}
				if agentText != "" {
					transcript = append(transcript, TranscriptEntry{Role: RoleAgent, Text: agentText})
				}
				send(true, p.Reason, "")
				return

			case "call.error":
				send(true, "error", "call failed")
				return
			}
		}
		send(true, "error", "stream interrupted")
	}()
	return ch
}
