package service

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"concierge/internal/events"
	"concierge/internal/models"
	"concierge/pkg/asterisk"
	"concierge/pkg/audio"
	"concierge/pkg/yandex"

	"github.com/google/uuid"
)

//go:embed filler_hold.pcm
var filler []byte

type CallService struct {
	Config       *models.AppConfig
	PBX          *asterisk.Client
	RealtimeURL  string
	SynthesisURL string
}
type Answer struct{ ID, Text string }
type Call struct {
	stats           *summary
	synthesize      speechFunc
	ID, Phone, Task string
	Interactive     bool
	Answers         <-chan Answer
	Emitter         events.Emitter
}

func (s *CallService) HandleCall(parent context.Context, call Call) {
	ctx, cancel := context.WithTimeout(parent, time.Duration(s.Config.Limits.MaxSeconds)*time.Second)
	defer cancel()
	start := time.Now()
	call.stats = &summary{Events: map[string]int{}}
	call.Emitter.Emit(events.NewCallStarted(call.ID, call.Phone))
	reason, err := s.run(ctx, call)
	switch ctx.Err() {
	case context.DeadlineExceeded:
		reason, err = "timeout", nil
		if !call.stats.Answered && call.stats.session != nil {
			reason = "no_answer"
		}
	case context.Canceled:
		reason, err = "cancelled", nil
	}
	if call.stats.session != nil && !call.stats.Answered && (reason == "no_answer" || reason == "audiosocket_timeout") {
		call.stats.DialOutcome = call.stats.session.DialOutcome()
	}
	call.stats.log(start, reason, err)
	call.Emitter.Emit(call.stats.terminalEvent(call.ID, reason, err))
}

// Once the callee has answered, technical failures must not be reported
// as failures to reach the restaurant. Keep the error source machine-readable.
func (m *summary) terminalEvent(id string, reason string, err error) events.Event {
	if !m.Answered && err != nil {
		return events.NewCallError(id, "Голосовой сервис недоступен", err.Error())
	}
	if !m.Answered && (reason == "no_answer" || reason == "audiosocket_timeout") {
		outcome := m.DialOutcome
		if outcome.DialStatus == "" {
			outcome.DialStatus = "unknown"
		}
		ev := events.NewCallEnded(id, reason)
		ev.Payload, _ = json.Marshal(struct {
			Reason string `json:"reason"`
			asterisk.DialOutcome
		}{reason, outcome})
		return ev
	}
	if !m.Answered || err == nil && reason != "timeout" {
		return events.NewCallEnded(id, reason)
	}
	source := "timeout"
	reason = "conversation_timeout"
	if err != nil {
		reason = "voice_error"
		switch err.Error() {
		case "role_guard":
			reason = "role_guard"
			source = reason
		case "greeting", "voice_stream", "instructions_update", "invalid_question", "input_overrun", "speech_format", "clarification_audio":
			source = err.Error()
		default:
			source = "internal"
		}
	}
	ev := events.NewCallEnded(id, reason)
	ev.Payload, _ = json.Marshal(map[string]string{"reason": reason, "source": source})
	return ev
}

func (s *CallService) run(ctx context.Context, c Call) (string, error) {
	emit := c.Emitter.Emit
	emit(events.NewCallConnecting(c.ID, "yandex"))
	emit(events.NewYandexConnecting(c.ID))
	instructions := models.BuildInstructions(time.Now(), c.Interactive, c.Task)
	ai, err := yandex.Connect(ctx, s.RealtimeURL, s.Config.APIKey, s.Config.Folder, instructions, c.Interactive)
	if err != nil {
		return "", errors.New("realtime_setup")
	}
	defer ai.Close()
	c.stats.event("session.updated")
	emit(events.NewYandexConnected(c.ID))
	emit(events.NewYandexSessionReady(c.ID))
	session, err := s.PBX.Dial(ctx, c.Phone, s.Config.Limits.MaxSeconds, c.Task)
	if err != nil {
		return "", errors.New("asterisk")
	}
	c.stats.session = session
	defer func() { s.PBX.Hangup(session); emit(events.NewAsteriskHangup(c.ID)) }()
	emit(events.NewAsteriskOriginateSent(c.ID, c.Phone))
	ringing := time.NewTimer(time.Until(session.AudioDeadline))
	defer ringing.Stop()
waiting:
	for {
		select {
		case <-ctx.Done():
			return "cancelled", nil
		case <-session.Done:
			select {
			case <-session.Ready:
				c.stats.Answered = true
				emit(events.NewAsteriskAudiosocketReady(c.ID))
				return "abonent_hangup", nil
			default:
				return "no_answer", nil
			}
		case <-ringing.C:
			return "audiosocket_timeout", nil
		case event, ok := <-ai.Events:
			if ok {
				c.stats.event(event.Type)
			}
			if !ok || event.Type == "error" {
				return "", errors.New("realtime")
			}
		case <-session.Ready:
			break waiting
		}
	}
	c.stats.Answered = true
	emit(events.NewAsteriskAudiosocketReady(c.ID))
	if ai.Respond() != nil {
		return "", errors.New("greeting")
	}
	c.synthesize = func(ctx context.Context, text string) ([]byte, error) {
		return yandex.Synthesize(ctx, s.SynthesisURL, s.Config.APIKey, text)
	}
	return converse(ctx, c, session, ai, session.Play)
}

func converse(ctx context.Context, c Call, s *asterisk.Session, ai *yandex.Client, play func([]byte) error) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	in := audio.NewStreamingResampler(8000, yandex.InputRate)
	out := audio.NewStreamingResampler(yandex.OutputRate, 8000)
	var t turn
	dialog := dialogue{task: c.Task, customer: models.CustomerName(c.Task), interactive: c.Interactive}
	var asr inputTranscript
	var pending clarification
	var firstRequest string
	if c.Interactive {
		firstRequest = models.DirectRequest(c.Task)
	}
	var timeout, repeat <-chan time.Time
	var finishing bool
	// During RTP silence suppression and dialplan Wait(), AudioSocket may
	// deliver no packets. VAD measures PCM samples, not elapsed wall time.
	inputClock := time.NewTicker(20 * time.Millisecond)
	defer inputClock.Stop()
	var pendingPCM []byte
	emit := c.Emitter.Emit
	interrupted := errors.New("voice_stream")
	for {
		select {
		case <-ctx.Done():
			return "cancelled", nil
		case <-s.Done:
			return "abonent_hangup", nil
		case <-s.Drained:
			select {
			case <-ctx.Done():
			case <-time.After(300 * time.Millisecond):
			}
			return "farewell", nil
		case answer, ok := <-c.Answers:
			if !ok {
				c.Answers = nil
				continue
			}
			if pending.id == "" || answer.ID != pending.id || pending.ready != nil {
				continue
			}
			spoken := spokenReply(answer.Text)
			if !dialog.permittedAnswer(spoken) {
				return "", errors.New("clarification_audio")
			}
			timeout, repeat = nil, nil
			pending.start(ctx, c.synthesize, spoken, false)
		case <-timeout:
			timeout, repeat = nil, nil
			emit(events.NewClarificationTimeout(c.ID, pending.id))
			pending.start(ctx, c.synthesize, "К сожалению, клиент пока не ответил.", true)
		case reply := <-pending.ready:
			if reply.err != nil {
				return "", errors.New("clarification_audio")
			}
			pcm, e := audio.NewStreamingResampler(yandex.OutputRate, 8000).Resample(reply.pcm)
			if e != nil || len(pcm) == 0 || play(pcm) != nil {
				return "", errors.New("clarification_audio")
			}
			c.stats.downlink.Add(reply.pcm)
			c.stats.OutputTurns++
			emit(events.NewYandexTextDelta(c.ID, reply.spoken))
			emit(events.NewYandexResponseDone(c.ID))
			if pending.id == "" {
				if ai.RecordSpoken(reply.spoken) != nil {
					return "", interrupted
				}
			} else {
				if !reply.timedOut {
					emit(events.NewClarificationResolved(c.ID, pending.id))
				}
				if ai.Resolve(pending.toolID, reply.spoken, reply.timedOut) != nil {
					return "", interrupted
				}
			}
			pending.id, pending.toolID, pending.ready = "", "", nil
		case <-dialog.deleteTimeout:
			// Missing acknowledgement: never wait indefinitely or request twice.
			c.stats.DeleteFallbacks++
			if !dialog.regenerate(ai) {
				return "", errors.New("role_guard")
			}
		case <-repeat:
			if play(filler) != nil {
				return "", interrupted
			}
			repeat = time.After(9 * time.Second)
		case frame := <-s.Input:
			if finishing {
				continue
			}
			pendingPCM = append(pendingPCM, frame...)
			if len(pendingPCM) > 16000*3 {
				return "", errors.New("input_overrun")
			}
		case <-inputClock.C:
			if finishing {
				continue
			}
			var chunk [320]byte
			n := copy(chunk[:], pendingPCM)
			pendingPCM = pendingPCM[n:]
			if n < len(chunk) {
				c.stats.SilenceFrames++
			}
			pcm, e := in.Resample(chunk[:])
			if e != nil || ai.SendPCM(pcm) != nil {
				return "", interrupted
			}
			c.stats.uplink.Add(pcm)
		case ev, ok := <-ai.Events:
			if ok {
				c.stats.event(ev.Type)
			}
			if dialog.deleting != "" {
				switch {
				case ev.Type == "conversation.item.deleted" && ev.ItemID == dialog.deleting, ev.DeleteRejected():
					if ev.DeleteRejected() {
						c.stats.DeleteFallbacks++
					}
					if !dialog.regenerate(ai) {
						return "", errors.New("role_guard")
					}
					continue
				case ev.Type == "input_audio_buffer.speech_started" || ev.Type == "response.created":
					// A new turn supersedes the pending repair. Never talk over it.
					dialog.clearDelete()
				}
			}
			if ev.DeleteRejected() {
				continue
			} // late reply after fallback
			if !ok || ev.Type == "error" {
				return "", interrupted
			}
			if ev.Type == "conversation.item.input_audio_transcription.completed" && ev.Transcript != "" {
				if text := asr.completed(ev.ItemID, ev.Transcript); text != "" {
					c.stats.InputTurns++
					emit(events.NewYandexInputTranscript(c.ID, text))
				}
			}
			if finishing || pending.discard(ev.Type) {
				continue
			}
			switch ev.Type {
			case "input_audio_buffer.speech_started":
				asr.newSpeech = true
				if len(t.speech.held) > 0 || t.speech.authorized {
					t.speech.interrupted = true
					t.speech.held = nil
				}
				if pending.id == "" && play([]byte{}) != nil {
					return "", interrupted
				}
				emit(events.NewYandexSpeechStarted(c.ID))
			case "input_audio_buffer.speech_stopped":
				emit(events.NewYandexSpeechStopped(c.ID))
			case "response.output_audio.delta":
				b, e := base64.StdEncoding.DecodeString(ev.Delta)
				if e != nil {
					return "", interrupted
				}
				c.stats.downlink.Add(b)
				pcm, e := out.Resample(b)
				if e != nil || t.speech.audio(pcm, play) != nil {
					return "", interrupted
				}
			case "response.output_audio_transcript.delta", "response.output_text.delta":
				t.addText(ev)
			case "response.output_audio_transcript.done", "response.output_text.done":
				t.addText(ev)
				// Never pass a partial delta through the early-release path.
				complete := ev.Transcript
				if ev.Type == "response.output_text.done" && t.transcript == "" {
					complete = ev.Text
				}
				// A tool call may be bundled with an unsolicited spoken question.
				// For interactive turns wait for the full list of output items.
				if !c.Interactive && t.speech.check(spokenText(complete), &dialog, c.stats, play) != nil {
					return "", interrupted
				}
			case "response.function_call_arguments.delta":
				t.args += ev.Delta
			case "response.function_call_arguments.done":
				args := ev.Arguments
				if args == "" {
					args = t.args
				}
				t.tool = yandex.Item{CallID: ev.CallID, Name: ev.Name, Arguments: args}
			case "response.output_item.done":
				t.rememberOutput(ev.Item)
				if ev.Item.Type == "function_call" {
					t.tool = ev.Item
				}
			case "response.done":
				// Only deltas of the same turn share a filter history. Samples held
				// for a blocked or interrupted turn must never enter the next one.
				out = audio.NewStreamingResampler(yandex.OutputRate, 8000)
				if ev.Response.Status == "failed" {
					return "", interrupted
				}
				spoken := t.finish(ev)
				if ev.Response.Status == "cancelled" || ev.Response.Status == "incomplete" {
					t.speech.interrupted = true
					t.speech.held = nil
				}
				if c.Interactive && !t.speech.interrupted && t.tool.CallID != "" && t.tool.Name == "ask_principal" {
					firstRequest = ""
					var a struct{ Question string }
					if json.Unmarshal([]byte(t.tool.Arguments), &a) != nil || strings.TrimSpace(a.Question) == "" {
						return "", errors.New("invalid_question")
					}
					pending = clarification{id: uuid.NewString(), toolID: t.tool.CallID, waitForCallee: true}
					emit(events.NewClarificationRequest(c.ID, pending.id, a.Question))
					if play(filler) != nil {
						return "", interrupted
					}
					timeout = time.After(30 * time.Second)
					repeat = time.After(9 * time.Second)
					t = turn{}
					continue
				}
				// For a simple request, do not let an invented question reach
				// the service provider even before the first clarification.
				if dialog.announced && firstRequest != "" && spoken != "" && !t.speech.interrupted {
					request := firstRequest
					firstRequest = ""
					if strings.Contains(spoken, "?") && !strings.Contains(strings.ToLower(spoken), "до свидания") && dialog.permittedAnswer(request) {
						t.speech.blocked = true
						if id := t.unplayedID(); id != "" && ai.DeleteUnplayedItem(id) != nil {
							return "", interrupted
						}
						pending = clarification{waitForCallee: true}
						pending.start(ctx, c.synthesize, request, false)
						t = turn{}
						continue
					}
				}
				if t.speech.check(spoken, &dialog, c.stats, play) != nil {
					return "", interrupted
				}
				if len(t.speech.held) > 0 && spoken == "" {
					t.speech.blocked = true
				}
				if dialog.announced && salutation.MatchString(normalized(spoken)) {
					c.stats.RepeatedGreetings++
				}
				if record := t.speech.record(spoken); record != "" {
					emit(events.NewYandexTextDelta(c.ID, record))
					c.stats.OutputTurns++
				}
				emit(events.NewYandexResponseDone(c.ID))
				if t.speech.blocked {
					c.stats.SpeechBlocked++
					if t.speech.dateBlocked {
						c.stats.DateBlocks++
					} else if t.speech.rejected != "" {
						c.stats.IdentityBlocks++
					}
					if !t.speech.interrupted && !dialog.correct(ai, t.unplayedID()) {
						if t.speech.dateBlocked {
							return "", errors.New("speech_format")
						}
						return "", errors.New("role_guard")
					}
					t = turn{}
					continue
				}
				if t.speech.interrupted {
					t = turn{}
					continue
				}
				if (!dialog.announced || dialog.correcting) && spoken != "" && !strings.Contains(strings.ToLower(spoken), "до свидания") {
					dialog.announced = true
					dialog.correcting = false
					if ai.UpdateInstructions(models.ContinueInstructions(time.Now(), c.Interactive, c.Task)) != nil {
						return "", errors.New("instructions_update")
					}
				}
				if ev.Response.Status != "cancelled" && strings.Contains(strings.ToLower(spoken), "до свидания") {
					finishing = true
					if play(nil) != nil {
						return "", interrupted
					}
				}
				t = turn{}
			}

		}
	}
}
