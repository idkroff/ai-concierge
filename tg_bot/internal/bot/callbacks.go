package bot

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"time"

	tele "gopkg.in/telebot.v3"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/usecase"
)

const bookingsPageSize = 10
const expiredBookingsPage = "Список броней изменился. Откройте /bookings ещё раз."

func (h *Handler) bookings(ctx context.Context, uid int64) usecase.Reply {
	return h.bookingsPage(ctx, uid, 0, "")
}

// Bind navigation to an ordered snapshot, not an array index stored on the
// session. An old list must never point at a different user's bookings.
func bookingsSnapshot(uid int64, items []entity.Booking) string {
	h := sha256.New()
	fmt.Fprintln(h, uid)
	for _, b := range items {
		fmt.Fprintf(h, "%q %d %d\n", b.ID, b.StartsAt.UnixMicro(), b.UpdatedAt.UnixMicro())
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:12])
}

// Normal 26-byte booking IDs keep the existing callback format. Resolve
// oversized legacy IDs only within the sender's active bookings.
func bookingButtonID(id string) string {
	if len(id) <= 60 && !strings.HasPrefix(id, "~") && !strings.ContainsAny(id, "\r\n") {
		return id
	}
	digest := sha256.Sum256([]byte(id))
	return fmt.Sprintf("~%x", digest[:16])
}

func (h *Handler) bookingsPage(ctx context.Context, uid int64, page int, snapshot string) usecase.Reply {
	items, err := h.store.Bookings.ListActive(ctx, uid, time.Now())
	if err != nil {
		return memoryError(err)
	}
	if len(items) == 0 {
		return usecase.Text("Активных броней нет")
	}
	pages := 1 + (len(items)-1)/bookingsPageSize
	version := bookingsSnapshot(uid, items)
	if page < 0 || page >= pages || snapshot != "" && version != snapshot {
		return usecase.Text(expiredBookingsPage)
	}
	r := usecase.Text("Ваши брони")
	if pages > 1 {
		r.Text += fmt.Sprintf(" · %d/%d", page+1, pages)
	}
	start := page * bookingsPageSize
	for i := start; i < min(start+bookingsPageSize, len(items)); i++ {
		b := items[i]
		name, rest := splitTelegramText(strings.Join(strings.Fields(b.Restaurant), " "), 300)
		if rest != "" {
			name += "…"
		}
		r.Text += fmt.Sprintf("\n%d. %s · %s · гостей: %d · подтверждена", i+1, name, b.StartsAt.In(usecase.Moscow).Format("02.01.2006 15:04"), b.Guests)
		r.Row(usecase.Button{Label: fmt.Sprintf("Подробнее · %d", i+1), Key: "bk", Data: bookingButtonID(b.ID)})
	}
	var nav []usecase.Button
	if page > 0 {
		nav = append(nav, usecase.Button{Label: "‹ Назад", Key: "bp", Data: strconv.Itoa(page-1) + "|" + version})
	}
	if page+1 < pages {
		nav = append(nav, usecase.Button{Label: "Далее ›", Key: "bp", Data: strconv.Itoa(page+1) + "|" + version})
	}
	if len(nav) > 0 {
		r.Row(nav...)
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
	case "bp":
		page, err := strconv.Atoi(id)
		if err != nil || page < 0 || strconv.Itoa(page) != id || len(arg) != 24 {
			return c.Send(expiredBookingsPage)
		}
		r = h.bookingsPage(ctx, uid, page, arg)
		edit = true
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
		if data == "" || len(data) > 60 {
			return c.Send(usecase.MissingBooking)
		}
		bookingID := data
		if strings.HasPrefix(data, "~") {
			items, err := h.store.Bookings.ListActive(ctx, uid, time.Now())
			if err != nil {
				return c.Send(memoryError(err).Text)
			}
			bookingID = ""
			for _, item := range items {
				if bookingButtonID(item.ID) == data {
					bookingID = item.ID
					break
				}
			}
			if bookingID == "" {
				return c.Send(usecase.MissingBooking)
			}
		}
		b, err := h.store.Bookings.Get(ctx, uid, bookingID)
		if err != nil {
			return c.Send(memoryError(err).Text)
		}
		if b.UserID != uid || b.Status != "confirmed" || !b.StartsAt.After(time.Now()) {
			return c.Send(usecase.MissingBooking)
		}
		if key == "ic" {
			return c.Send(calendar(*b))
		}
		history, err := h.store.Bookings.History(ctx, uid, b.ID)
		if err != nil {
			return c.Send(memoryError(err).Text)
		}
		card := *b
		card.ID = bookingButtonID(b.ID)
		r = usecase.BookingCard(card, history)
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
			final := status(upd) + "\nЗвонок завершён"
			if len(upd.Transcript) == 0 && (upd.EndReason == "no_answer" || upd.EndReason == "audiosocket_timeout" || upd.EndReason == "timeout") {
				final = "📞 Звонок завершён без соединения"
			}
			_, _ = bot.Edit(msg, final, &tele.ReplyMarkup{})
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
			_, _ = bot.Send(chat, "Вопрос во время звонка\n"+upd.ClarificationQuestion+"\n\nОтветьте в течение 30 секунд. Напишите короткую фразу для собеседника — я озвучу её дословно.")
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
