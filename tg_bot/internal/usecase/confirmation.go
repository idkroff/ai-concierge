package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
)

func guestText(n uint32) string {
	word := "гостей"
	if n%100 < 11 || n%100 > 14 {
		switch n % 10 {
		case 1:
			word = "гость"
		case 2, 3, 4:
			word = "гостя"
		}
	}
	return fmt.Sprintf("%d %s", n, word)
}

// Speak the full phrase. Reading the nominative label on the Telegram
// card after "на" can produce a wrong case for the number or the noun.
func partySize(n uint32) string {
	phrases := [...]string{"", "на одного человека", "на двоих", "на троих", "на четверых", "на пятерых", "на шестерых", "на семерых", "на восьмерых", "на девятерых", "на десятерых"}
	if n > 0 && n < uint32(len(phrases)) {
		return phrases[n]
	}
	if n%10 == 1 && n%100 != 11 {
		return fmt.Sprintf("для группы из %d человека", n)
	}
	return fmt.Sprintf("для группы из %d человек", n)
}

func shortChange(a, b time.Time) string {
	x, y := a.In(Moscow), b.In(Moscow)
	if x.Format(time.DateOnly) == y.Format(time.DateOnly) {
		return x.Format("15:04") + " → " + y.Format("15:04") + ", " + x.Format("02.01.2006")
	}
	return stamp(x) + " → " + stamp(y)
}

func (u *BookingUsecase) confirmation(ctx context.Context, d *Dialog, t *Task) Reply {
	d.Task = nil
	if t.Type != entity.Other && !t.Booking.StartsAt.After(time.Now()) {
		return Text("Укажите будущую дату и время и повторите поручение.")
	}
	count, err := u.Store.Calls.GetTodayCount(ctx, t.UserID)
	if err != nil {
		return Text(Unavailable)
	}
	if count >= DailyLimit {
		return Text(LimitText)
	}
	b := &t.Booking
	r := Text("")
	no := "Не бронировать"
	detail := ""
	if b.Address != "" {
		detail = "\n" + b.Address
	}
	if t.Detail != "" && t.Detail != b.Address {
		detail += "\n" + t.Detail
	}
	header := strings.TrimSpace(b.Restaurant + "\n" + b.Phone + detail)
	switch t.Type {
	case entity.Other:
		no = "Не звонить"
		r.Text = header + "\n\n" + b.Context + "\n\nПозвонить?"
	case entity.NewBooking, entity.Repeat:
		b.Preferences = nil
		// A repeated request for an already saved preference is still removable.
		// Excluding it must not resurrect the same wording through RequestNote.
		note := t.Intent.RequestNote
		for _, p := range t.Applied {
			if note != "" && NormKey(note) == NormKey(p.Value) {
				note = ""
			}
			if slices.Contains(t.Excluded, p.ID) {
				continue
			}
			b.Preferences = append(b.Preferences, p.Value)
			r.Row(Button{"Убрать " + p.Value, "px", t.ID + "|" + p.ID})
		}
		if note != "" {
			b.Preferences = append(b.Preferences, note)
		}
		r.Text = fmt.Sprintf("Забронировать столик?\n%s\n%s, %s\nИмя: %s", header, stamp(b.StartsAt), guestText(b.Guests), b.UserName)
	case entity.Reschedule:
		no = "Не менять"
		r.Text = fmt.Sprintf("Перенести бронь?\n%s\n%s, %s\nИмя: %s", header, shortChange(t.Before.StartsAt, b.StartsAt), guestText(b.Guests), b.UserName)
	case entity.Cancel:
		no = "Не менять"
		r.Text = fmt.Sprintf("Отменить бронь?\n%s\n%s, %s\nИмя: %s", header, stamp(b.StartsAt), guestText(b.Guests), b.UserName)
	}
	if len(b.Preferences) > 0 {
		r.Text += "\nУчту: " + strings.Join(b.Preferences, ", ")
	}
	if len([]rune(r.Text)) > 3900 || len(r.Rows) > 98 {
		return Text("Слишком много деталей для одного подтверждения. Сократите запрос или отредактируйте /memory.")
	}
	r.Row(Button{"Подтвердить", "cf", t.ID}, Button{no, "cx", t.ID})
	r.Confirmation = true
	t.Ready = true
	d.Task = t
	return r
}

func (u *BookingUsecase) ExcludePreference(ctx context.Context, d *Dialog, t *Task, pid string) Reply {
	if t.Ready && !slices.Contains(t.Excluded, pid) {
		for _, p := range t.Applied {
			if p.ID == pid {
				t.Excluded = append(t.Excluded, pid)
				u.Log(t.UserID, t, "preference_excluded", map[string]any{"pref_id": pid, "category": p.Category}, time.Now())
				return u.confirmation(ctx, d, t)
			}
		}
	}
	return Text(MissingFact)
}

func (t *Task) callContext() string {
	b := t.Booking
	var request string
	switch t.Type {
	case entity.Other:
		request = b.Context
	case entity.NewBooking, entity.Repeat:
		request = "Забронируй столик " + partySize(b.Guests) + ". "
		if len(b.Preferences) > 0 {
			// Include only the wishes kept on the confirmed card. Put them
			// in the request itself, before the instructions on how to close.
			request += "В первой просьбе обязательно передай все пожелания клиента дословно: «" + strings.Join(b.Preferences, ", ") + "». "
		}
		request += fmt.Sprintf("Заведение — «%s». Дата и время по Москве — %s.", b.Restaurant, stamp(b.StartsAt))
	case entity.Reschedule, entity.Cancel:
		request = fmt.Sprintf("У клиента есть бронь в %s на %s по Москве, %s на имя %s. ", b.Restaurant, stamp(t.Before.StartsAt), guestText(t.Before.Guests), b.UserName)
		if t.Type == entity.Cancel {
			request += "Отмени эту бронь."
		} else {
			request += "Перенеси именно эту бронь на " + stamp(b.StartsAt) + " по Москве."
		}
	}
	if t.Type != entity.Other {
		request += " Получи явное подтверждение от ресторана. При отказе узнай причину. Не меняй параметры без согласования."
	}
	if t.Type == entity.Reschedule {
		oldTime, newTime := t.Before.StartsAt.In(Moscow), b.StartsAt.In(Moscow)
		// Give the spoken request both endpoints without changing the
		// machine-readable lead used to select the isolated PBX fixture.
		if oldTime.Format(time.DateOnly) == newTime.Format(time.DateOnly) {
			request += fmt.Sprintf(" В первой просьбе о переносе скажи «с %s на %s».", oldTime.Format("15:04"), newTime.Format("15:04"))
		} else {
			request += " В первой просьбе о переносе назови обе даты, исходное и новое время."
		}
	}
	if len(b.Preferences) > 0 && t.Type == entity.Reschedule {
		request += "\nПожелания клиента: " + strings.Join(b.Preferences, ", ")
	}
	if b.UserName != "" {
		request += fmt.Sprintf("\nТы ассистент клиента. Не представляйся именем клиента. Имя клиента — %s. Называй его при оформлении или по запросу.", b.UserName)
	}
	return request
}

type LiveCall struct {
	ID      string
	Task    *Task
	Updates <-chan CallUpdate
	Respond func(string, string) error
}

func (u *BookingUsecase) Confirm(ctx context.Context, d *Dialog, user entity.User, taskID string) (*LiveCall, Reply) {
	return u.ConfirmAt(ctx, d, user, taskID, time.Now())
}

func (u *BookingUsecase) ConfirmAt(ctx context.Context, d *Dialog, user entity.User, taskID string, clicked time.Time) (*LiveCall, Reply) {
	t := d.Task
	if t == nil || t.UserID != user.UserID || t.ID != taskID || !t.Ready {
		return nil, Text(Closed)
	}
	d.Task = nil
	uid := t.UserID
	u.Log(uid, t, "task_confirmed", map[string]any{"messages_in_task": t.Messages, "eligible_preferences": len(t.Applied) > 0}, clicked)
	b := t.Booking
	if t.Type != entity.Other && !b.StartsAt.After(time.Now()) {
		return nil, Text(Closed)
	}
	if t.Type == entity.Reschedule || t.Type == entity.Cancel {
		cur, err := u.Store.Bookings.Get(ctx, uid, b.ID)
		if errors.Is(err, repo.ErrBookingNotFound) {
			return nil, Text(MissingBooking)
		}
		if err != nil {
			return nil, Text(Unavailable)
		}
		if cur.Status != "confirmed" || !cur.StartsAt.After(time.Now()) || !cur.StartsAt.Equal(t.Before.StartsAt) || cur.LastCallID != b.LastCallID {
			return nil, Text(Closed)
		}
	}
	if len(b.Preferences) > 0 && (t.Type == entity.NewBooking || t.Type == entity.Repeat) {
		active, err := u.Store.Preferences.ListActive(ctx, uid)
		if err != nil {
			return nil, Text(Unavailable)
		}
		for _, p := range t.Applied {
			if !slices.Contains(t.Excluded, p.ID) && !slices.ContainsFunc(active, func(v entity.Preference) bool { return v.ID == p.ID }) {
				return nil, Text("Пожелания изменились. Повторите поручение.")
			}
		}
	}
	token, err := u.Store.Calls.Reserve(ctx, uid, DailyLimit)
	if err != nil {
		return nil, Text(Unavailable)
	}
	if token == "" {
		return nil, Text(LimitText)
	}

	for _, p := range t.Applied {
		if !slices.Contains(t.Excluded, p.ID) {
			u.Log(uid, t, "preference_applied", map[string]any{"pref_id": p.ID, "category": p.Category}, time.Now())
		}
	}
	callID, events, respond, err := u.Caller.StartCall(ctx, t.ID, b.Phone, t.callContext(), user.InteractiveMode)
	if err != nil {
		if errors.Is(err, repo.ErrStartUnknown) {
			return nil, Text("Не удалось проверить запуск. Перед повтором уточните результат звонка.")
		}
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := u.Store.Calls.Release(release, uid, token); err != nil {
			return nil, Text("Звонок не начался. Не удалось восстановить лимит.")
		}
		return nil, Text("Не удалось инициировать звонок. Проверьте номер и повторите поручение.")
	}
	u.Log(uid, t, "call_started", map[string]any{"call_id": callID}, time.Now())
	return &LiveCall{callID, t, watchEvents(events), respond}, Text("📞 Подключение…")
}
