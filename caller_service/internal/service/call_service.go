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
	Config      *models.AppConfig
	PBX         *asterisk.Client
	RealtimeURL string
}
type Answer struct{ ID, Text string }
type Call struct {
	stats           *summary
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
	case context.Canceled:
		reason, err = "cancelled", nil
	}
	call.stats.log(start, reason, err)
	if err != nil {
		call.Emitter.Emit(events.NewCallError(call.ID, "Голосовой сервис недоступен", err.Error()))
		return
	}
	call.Emitter.Emit(events.NewCallEnded(call.ID, reason))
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
	ringing := time.NewTimer(30 * time.Second)
	defer ringing.Stop()
waiting:
	for {
		select {
		case <-ctx.Done():
			return "cancelled", nil
		case <-session.Done:
			return "no_answer", nil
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
	emit(events.NewAsteriskAudiosocketReady(c.ID))
	if ai.Respond() != nil {
		return "", errors.New("greeting")
	}
	return converse(ctx, c, session, ai, session.Play)
}

func converse(ctx context.Context, c Call, s *asterisk.Session, ai *yandex.Client, play func([]byte) error) (string, error) {
	in := audio.NewStreamingResampler(8000, yandex.InputRate)
	out := audio.NewStreamingResampler(yandex.OutputRate, 8000)
	var t turn
	dialog := dialogue{task: c.Task, customer: models.CustomerName(c.Task), interactive: c.Interactive}
	var asr inputTranscript
	var pending, toolID string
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
		case answer := <-c.Answers:
			if pending == "" || answer.ID != pending {
				continue
			}
			if ai.Answer(toolID, answer.Text) != nil {
				return "", interrupted
			}
			emit(events.NewClarificationResolved(c.ID, pending))
			pending, toolID, timeout, repeat = "", "", nil, nil
		case <-timeout:
			if ai.Answer(toolID, "Клиент не ответил вовремя. Не придумывай ответ, вежливо сообщи об этом.") != nil {
				return "", interrupted
			}
			emit(events.NewClarificationTimeout(c.ID, pending))
			pending, toolID, timeout, repeat = "", "", nil, nil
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
			if !ok || ev.Type == "error" {
				return "", interrupted
			}
			if ev.Type == "conversation.item.input_audio_transcription.completed" && ev.Transcript != "" {
				if text := asr.completed(ev.ItemID, ev.Transcript); text != "" {
					c.stats.InputTurns++
					emit(events.NewYandexInputTranscript(c.ID, text))
				}
			}
			if finishing {
				continue
			}
			switch ev.Type {
			case "input_audio_buffer.speech_started":
				asr.newSpeech = true
				if len(t.speech.held) > 0 || t.speech.authorized {
					t.speech.interrupted = true
					t.speech.held = nil
				}
				if pending == "" && play([]byte{}) != nil {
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
				if t.speech.check(spokenText(complete), &dialog, c.stats, play) != nil {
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
				if ev.Item.Type == "function_call" {
					t.tool = ev.Item
				}
			case "response.done":
				if ev.Response.Status == "failed" {
					return "", interrupted
				}
				spoken := t.finish(ev)
				if ev.Response.Status == "cancelled" || ev.Response.Status == "incomplete" {
					t.speech.interrupted = true
					t.speech.held = nil
				}
				if t.speech.check(spoken, &dialog, c.stats, play) != nil {
					return "", interrupted
				}
				if len(t.speech.held) > 0 && spoken == "" {
					t.speech.blocked = true
				}
				if record := t.speech.record(spoken); record != "" {
					emit(events.NewYandexTextDelta(c.ID, record))
					c.stats.OutputTurns++
				}
				emit(events.NewYandexResponseDone(c.ID))
				if t.speech.blocked {
					c.stats.SpeechBlocked++
					if !t.speech.interrupted && !dialog.correct(ai) {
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
				if c.Interactive && pending == "" && t.tool.CallID != "" && t.tool.Name == "ask_principal" {
					var a struct{ Question string }
					if json.Unmarshal([]byte(t.tool.Arguments), &a) != nil || strings.TrimSpace(a.Question) == "" {
						return "", errors.New("invalid_question")
					}
					pending = uuid.NewString()
					toolID = t.tool.CallID
					emit(events.NewClarificationRequest(c.ID, pending, a.Question))
					if play(filler) != nil {
						return "", interrupted
					}
					timeout = time.After(30 * time.Second)
					repeat = time.After(9 * time.Second)
				} else if pending == "" && ev.Response.Status != "cancelled" && strings.Contains(strings.ToLower(spoken), "до свидания") {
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
