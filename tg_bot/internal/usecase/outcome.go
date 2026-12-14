package usecase

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"tg_bot/internal/domain/entity"
)

func Card(b entity.Booking, changes []entity.BookingChange) string {
	state := map[string]string{"confirmed": "подтверждена", "rejected": "отклонена", "no_answer": "не дозвонились", "cancelled": "отменена"}[b.Status]
	line := fmt.Sprintf("%s · %s\n%s\n%s, %s\nИмя: %s", b.Restaurant, state, b.Phone, stamp(b.StartsAt), guestText(b.Guests), b.UserName)
	if b.Address != "" {
		line += "\nАдрес: " + b.Address
	}
	if len(b.Preferences) > 0 {
		line += "\nПожелания: " + strings.Join(b.Preferences, ", ")
	}
	for _, c := range changes {
		if c.Action == "created" {
			continue
		}
		action := "Отмена"
		if c.Action == "reschedule" {
			action = shortChange(c.OldParams.StartsAt, c.NewParams.StartsAt)
		}
		result := map[string]string{"agreed": "согласие", "refused": "отказ", "no_answer": "нет ответа", "interrupted": "разговор прервался"}[c.Outcome]
		if c.OutcomeReason != "" {
			result += " (" + c.OutcomeReason + ")"
		}
		line += fmt.Sprintf("\n%s · %s · %s", stamp(c.CreatedAt), action, result)
	}
	return line
}

func BookingCard(b entity.Booking, changes []entity.BookingChange) Reply {
	r := Text(Card(b, changes))
	if b.Status == "confirmed" && b.StartsAt.After(time.Now()) {
		r.Row(Button{"Добавить в календарь", "ic", b.ID})
	}
	return r
}

func (u *BookingUsecase) judge(ctx context.Context, t *Task, upd CallUpdate) (string, Outcome) {
	if upd.EndReason == "cancelled" && !slices.ContainsFunc(upd.Transcript, func(line TranscriptEntry) bool { return line.Role == RoleCallee && strings.TrimSpace(line.Text) != "" }) {
		return "cancelled", Outcome{}
	}
	if upd.EndReason == "no_answer" || upd.EndReason == "audiosocket_timeout" || upd.EndReason == "timeout" {
		return "no_answer", Outcome{}
	}
	switch upd.EndReason {
	case "farewell", "abonent_hangup", "cancelled", "role_guard", "conversation_timeout", "voice_error":
		// If the other party spoke, its actual decision can precede a failure
		// in the assistant's closing turn. Check the conversation separately.
	default:
		return "interrupted", Outcome{}
	}
	for _, line := range upd.Transcript {
		if line.Role != RoleCallee || strings.TrimSpace(line.Text) == "" {
			continue
		}
		if u.Model == nil {
			break
		}
		start := time.Now()
		var out Outcome
		var err error
		if judge, ok := u.Model.(ExpectedJudge); ok && t.Type != entity.Other {
			out, err = judge.JudgeExpected(ctx, t.Type, upd.Transcript, t.Before, t.Booking.BookingDraft)
		} else {
			out, err = u.Model.Judge(ctx, t.Type, upd.Transcript)
		}
		u.modelEvent(t, "outcome", start)
		if err != nil || !out.StaffSpoke || out.Agreed && out.Refused {
			break
		}
		if Sensitive(out.Summary) {
			out.Summary = ""
		}
		if out.Agreed {
			return "agreed", out
		}
		if out.Refused {
			if Sensitive(out.Reason) || strings.TrimSpace(out.Reason) == "" {
				out.Reason = "причина не указана"
			}
			return "refused", out
		}
		return "interrupted", out
	}
	return "interrupted", Outcome{}
}

// A progress indication alone does not establish that the handset rang.
// Neither a network rejection nor an engaged line is a refusal by staff.
func (u CallUpdate) dialExplanation() string {
	switch u.DialStatus {
	case "ringing":
		return "вызов остался без ответа"
	case "busy":
		return "линия занята"
	case "rejected":
		return "вызов отклонён до соединения"
	case "unavailable":
		return "оператор не смог установить соединение"
	case "progress":
		return "оператор принял запрос, но не подтвердил, что вызов дошёл до абонента"
	default:
		return "соединение не установлено"
	}
}

// A confirmed table does not imply the assistant voiced every request.
// Check inflections locally, without another model call or a repeat dial.
func wishesMentioned(wishes []string, lines []TranscriptEntry) bool {
	for _, wish := range wishes {
		key := " " + NormKey(wish) + " "
		if !slices.ContainsFunc(lines, func(line TranscriptEntry) bool {
			return (line.Role == RoleAgent || line.Role == RoleCallee) &&
				!strings.HasPrefix(strings.TrimSpace(line.Text), "[") &&
				strings.Contains(" "+NormKey(line.Text)+" ", key)
		}) {
			return false
		}
	}
	return true
}

func (u *BookingUsecase) OnCallEnded(ctx context.Context, call *LiveCall, upd CallUpdate) (reply Reply) {
	var warning string
	switch upd.EndReason {
	case "role_guard":
		warning = "Защита остановила звонок, чтобы помощник не выдал себя за клиента."
	case "voice_error", "error":
		warning = "Произошёл сбой голосового сервиса. Перед повтором проверьте результат разговора."
	case "conversation_timeout":
		warning = "Время разговора истекло."
	}
	if warning != "" {
		defer func() { reply.Text += "\n" + warning }()
	}
	t := call.Task
	outcome, out := u.judge(ctx, t, upd)
	var dialReason string
	if outcome == "no_answer" {
		dialReason = upd.dialExplanation()
	}
	u.Log(t.UserID, t, "call_result", map[string]any{"call_id": call.ID, "end_reason": upd.EndReason, "agreed": outcome == "agreed", "refused": outcome == "refused", "status": outcome}, time.Now())
	if outcome == "cancelled" {
		if t.Type == entity.Cancel || t.Type == entity.Reschedule {
			h := &entity.BookingChange{UserID: t.UserID, BookingID: t.Booking.ID, ID: id(), Action: entity.HistoryAction(t.Type), OldParams: t.Before, NewParams: t.Booking.BookingDraft, CallID: call.ID, Outcome: "interrupted", CreatedAt: time.Now().UTC(), StartedAt: t.StartedAt}
			if err := u.Store.Bookings.AppendHistory(ctx, t.UserID, h); err != nil {
				return Text("Звонок отменён. Не удалось записать попытку в историю.")
			}
		}
		return Text("Звонок отменён до разговора. Изменений нет.")
	}
	if t.Type == entity.Other {
		if out.Summary != "" {
			return Text("Итог звонка\n" + out.Summary)
		}
		if outcome == "no_answer" {
			return Text("Не дозвонились — " + dialReason + ".")
		}
		return Text("Звонок завершён. Проверьте результат по диалогу выше.")
	}
	now := time.Now().UTC()
	b := t.Booking
	b.LastCallID = call.ID
	b.Context = ""
	b.UpdatedAt = now
	change := entity.BookingChange{UserID: t.UserID, BookingID: b.ID, ID: id(), OldParams: t.Before, NewParams: b.BookingDraft, CallID: call.ID, Outcome: outcome, CreatedAt: now, StartedAt: t.StartedAt}
	if outcome == "refused" {
		change.OutcomeReason = out.Reason
	} else if dialReason != "" {
		change.OutcomeReason = dialReason
	}
	var err error
	var r Reply
	if t.Type == entity.NewBooking || t.Type == entity.Repeat {
		change.Action = "created"
		b.CreatedAt = now
		switch outcome {
		case "agreed":
			b.Status = "confirmed"
			r = BookingCard(b, nil)
			if !wishesMentioned(b.Preferences, upd.Transcript) {
				r.Text += "\nНе все пожелания удалось найти в расшифровке. Если они важны, уточните их у ресторана."
			}
		case "refused":
			b.Status = "rejected"
			r = Text("Ресторан отказал (" + out.Reason + ")")
		case "no_answer":
			b.Status = "no_answer"
			r = Text("Не дозвонились — " + dialReason + ".")
		default:
			b.Status = "no_answer"
			r = Text("Разговор прервался")
		}
		err = u.Store.Bookings.Create(ctx, &b, &change)
	} else {
		change.Action = entity.HistoryAction(t.Type)
		if outcome == "agreed" {
			if t.Type == entity.Cancel {
				b.Status = "cancelled"
				r = Text("Бронь отменена")
			} else {
				r = BookingCard(b, []entity.BookingChange{change})
			}
			err = u.Store.Bookings.Update(ctx, &b, &change)
		} else {
			reason := map[string]string{"refused": "ресторан отказал (" + out.Reason + ")", "no_answer": dialReason, "interrupted": "разговор прервался"}[outcome]
			if upd.EndReason == "timeout" || upd.DialStatus == "ringing" && outcome == "no_answer" {
				reason = "ресторан не ответил"
			}
			prefix := "Перенос не подтверждён: "
			if t.Type == entity.Cancel {
				prefix = "Отмена не подтверждена: "
			}
			r = Text(prefix + reason)
			err = u.Store.Bookings.AppendHistory(ctx, t.UserID, &change)
		}
	}
	if err != nil {
		return Text(r.Text + "\nНе удалось сохранить результат. Проверьте бронь у ресторана перед повтором.")
	}
	transcript := make([]entity.TranscriptEntry, 0, len(upd.Transcript))
	for _, line := range upd.Transcript {
		if Sensitive(line.Text) {
			line.Text = "[скрыто]"
		}
		transcript = append(transcript, line)
	}
	err = u.Store.Transcripts.Save(ctx, &entity.CallTranscript{UserID: t.UserID, TaskID: t.ID, TaskType: t.Type, CallID: call.ID, BookingID: b.ID, Transcript: transcript, EndReason: upd.EndReason, Summary: out.Summary, CreatedAt: now, StartedAt: t.StartedAt})
	if err != nil {
		r.Text += "\nНе удалось сохранить расшифровку звонка."
	}
	if outcome != "agreed" {
		r.Row(Button{"Уточнить и повторить", "rt", t.ID})
	}
	return r
}

func (u *BookingUsecase) Retry(ctx context.Context, d *Dialog, old *Task) Reply {
	t := *old
	t.ID = id()
	t.StartedAt = time.Now()
	t.Messages = 0
	t.Ready = false
	t.Applied = nil
	t.Excluded = nil
	t.Booking.StartedAt = t.StartedAt
	if t.Type == entity.NewBooking || t.Type == entity.Repeat {
		t.Booking.ID = id()
	}
	u.Log(t.UserID, &t, "task_started", nil, t.StartedAt)
	if t.Type == entity.Cancel {
		return u.confirmation(ctx, d, &t)
	}
	if t.Type == entity.Reschedule {
		t.Booking.BookingDraft = t.Before
		t.Intent = Intent{Type: t.Type}
		t.Slot = "change"
	} else {
		t.Intent.NewDate = ""
		t.Intent.NewTime = ""
		t.Intent.SearchDate = ""
		t.Intent.SearchTime = ""
		t.Slot = "date"
	}
	d.Task = &t
	return Text("Уточните дату и время. Перед звонком я снова попрошу подтверждение.")
}
