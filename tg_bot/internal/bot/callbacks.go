package bot

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	tele "gopkg.in/telebot.v3"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/usecase"
)

func (h *Handler) bookings(ctx context.Context, uid int64) usecase.Reply {
	items, err := h.store.Bookings.ListActive(ctx, uid, time.Now())
	if err != nil {
		return memoryError(err)
	}
	if len(items) == 0 {
		return usecase.Text("Активных броней нет")
	}
	r := usecase.Text("Ваши брони")
	for i, b := range items {
		r.Text += fmt.Sprintf("\n%d. %s · %s · гостей: %d · подтверждена", i+1, b.Restaurant, b.StartsAt.In(usecase.Moscow).Format("02.01.2006 15:04"), b.Guests)
		r.Row(usecase.Button{Label: fmt.Sprintf("Подробнее · %d", i+1), Key: "bk", Data: b.ID})
	}
	return r
}

func (h *Handler) callback(ctx context.Context, c tele.Context, s *session, user entity.User, reply *usecase.Reply, at time.Time) error {
	uid := user.UserID
	key, data := c.Callback().Unique, c.Data()
	id, arg, _ := strings.Cut(data, "|")
	r := usecase.Text(usecase.Closed)
	edit := false
	switch key {
	case "pg":
		page, err := strconv.Atoi(data)
		if err != nil {
			return c.Send(usecase.Closed)
		}
		r = h.preferences(ctx, uid, page)
		edit = true
	case "pe", "pd", "pf":
		r = h.fact(ctx, s, uid, key, data)
		edit = key != "pe"
	case "fa", "fn":
		r = h.erase(ctx, s, uid, key, data)
		edit = true
	case "bk", "ic":
		b, err := h.store.Bookings.Get(ctx, uid, data)
		if err != nil {
			return c.Send(memoryError(err).Text)
		}
		if key == "ic" {
			if b.Status != "confirmed" || !b.StartsAt.After(time.Now()) {
				return c.Send(usecase.MissingBooking)
			}
			return c.Send(calendar(*b))
		}
		history, err := h.store.Bookings.History(ctx, uid, b.ID)
		if err != nil {
			return c.Send(memoryError(err).Text)
		}
		r = usecase.BookingCard(*b, history)
	case "rt":
		if s.call == nil && s.retry != nil && s.retry.ID == data {
			r = h.booking.Retry(ctx, &s.Dialog, s.retry)
			s.retry = nil
		}
	case "cf", "cx", "bs", "px", "ts":
		t := s.Task
		if s.call != nil || t == nil || t.ID != id || t.UserID != uid {
			if key == "bs" {
				return c.Send(usecase.MissingBooking)
			}
			if key == "px" {
				return c.Send(usecase.MissingFact)
			}
			return c.Send(usecase.Closed)
		}
		switch key {
		case "cf":
			if data != id || !t.Ready {
				return c.Send(usecase.Closed)
			}
			var live *usecase.LiveCall
			live, r = h.booking.ConfirmAt(ctx, &s.Dialog, user, id, at)
			if live != nil {
				s.retry = nil
				s.call = live
				r.Row(usecase.Button{Label: "Завершить звонок", Key: "stop", Data: id})
				*reply = r
				err := sendReply(c, r, true)
				go h.stream(c.Bot(), c.Chat(), c.Message(), s, live)
				return err
			}
		case "cx":
			s.Task = nil
			r = usecase.Text("Звонок отменён. Изменений нет.")
		case "bs":
			r = h.booking.SelectCandidate(ctx, &s.Dialog, t, arg)
		case "px":
			r = h.booking.ExcludePreference(ctx, &s.Dialog, t, arg)
		case "ts":
			r = h.booking.SuggestedTime(ctx, &s.Dialog, t, arg)
		}
		edit = true
	}
	*reply = r
	return sendReply(c, r, edit)
}

func (h *Handler) stream(bot *tele.Bot, chat *tele.Chat, msg *tele.Message, s *session, call *usecase.LiveCall) {
	var last time.Time
	for upd := range call.Updates {
		s.Lock()
		if s.call != call || call.Task.StartedAt.Before(s.cleared) {
			if upd.Ended && s.call == call {
				s.call = nil
			}
			s.Unlock()
			continue
		}
		switch {
		case upd.Ended:
			s.clarification = ""
			_, _ = bot.Edit(msg, status(upd)+"\nЗвонок завершён", &tele.ReplyMarkup{})
			ctx, cancel := context.WithTimeout(h.ctx, 15*time.Second)
			r := h.booking.OnCallEnded(ctx, call, upd)
			cancel()
			s.call = nil
			for _, row := range r.Rows {
				for _, btn := range row {
					if btn.Key == "rt" {
						s.retry = call.Task
					}
				}
			}
			_, _ = bot.Send(chat, r.Text, markup(r))
		case upd.ClarificationQuestion != "":
			s.clarification = upd.ClarificationID
			s.deadline = time.Now().Add(29 * time.Second)
			_, _ = bot.Send(chat, "Вопрос во время звонка\n"+upd.ClarificationQuestion+"\n\nОтветьте в течение 30 секунд.")
		case upd.Notice != "":
			s.clarification = ""
			_, _ = bot.Send(chat, upd.Notice)
		case time.Since(last) > time.Second:
			r := usecase.Text(status(upd))
			r.Row(usecase.Button{Label: "Завершить звонок", Key: "stop", Data: call.Task.ID})
			_, _ = bot.Edit(msg, r.Text, markup(r))
			last = time.Now()
		}
		s.Unlock()
	}
}

func status(upd usecase.CallUpdate) string {
	var text strings.Builder
	for _, v := range upd.Transcript {
		label := map[string]string{usecase.RoleAgent: "Ассистент", usecase.RoleCallee: "Собеседник", usecase.RoleSystem: "Связь"}[v.Role]
		fmt.Fprintf(&text, "%s: %s\n", label, v.Text)
	}
	if upd.AbonentSpeaking {
		text.WriteString("Собеседник говорит…")
	}
	lines := []rune(text.String())
	if len(lines) > 3600 {
		lines = lines[len(lines)-3600:]
	}
	return "📞 Звонок\n" + string(lines)
}
