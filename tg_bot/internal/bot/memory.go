package bot

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	tele "gopkg.in/telebot.v3"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/usecase"
)

func (h *Handler) notify(b *tele.Bot, uid int64, prefs []entity.Preference) {
	s := h.session(uid)
	s.Lock()
	defer s.Unlock()
	r := usecase.Reply{}
	var names []string
	ctx, cancel := context.WithTimeout(h.ctx, 2*time.Second)
	defer cancel()
	for _, p := range prefs {
		if !s.cleared.Before(p.StartedAt) {
			continue
		}
		if _, err := h.store.Preferences.Get(ctx, uid, p.ID); err != nil {
			continue
		}
		names = append(names, p.Value)
		label := "Забыть"
		if len(prefs) > 1 {
			label += " " + p.Value
		}
		r.Row(usecase.Button{Label: label, Key: "pf", Data: p.ID})
	}
	if len(names) > 0 {
		_, _ = b.Send(&tele.User{ID: uid}, "Запомнил: "+strings.Join(names, ", "), markup(r))
	}
}

func (h *Handler) preferences(ctx context.Context, uid int64, page int) usecase.Reply {
	items, err := h.store.Preferences.ListActive(ctx, uid)
	if err != nil {
		return usecase.Text(usecase.Unavailable)
	}
	if len(items) == 0 {
		return usecase.Text("Я пока ничего о вас не запомнил")
	}
	labels := map[entity.PrefCategory]string{entity.Hall: "Зал", entity.Table: "Стол", entity.Menu: "Меню", entity.Time: "Время"}
	page = min(max(0, page), (len(items)-1)/10)
	r := usecase.Text("Ваши пожелания")
	for i, p := range items[page*10 : min(len(items), (page+1)*10)] {
		source := "«" + p.SourceQuote + "»"
		if p.SourceType == "manual" {
			source = "исправлено вручную"
		}
		r.Text += fmt.Sprintf("\n\n%d. %s · %s\n%s · %s", i+1, labels[p.Category], p.Value, p.CreatedAt.In(usecase.Moscow).Format("02.01.2006"), source)
		prefix := ""
		if len(items) > 1 {
			prefix = strconv.Itoa(i+1) + ". "
		}
		r.Row(usecase.Button{Label: prefix + "Исправить", Key: "pe", Data: p.ID}, usecase.Button{Label: prefix + "Удалить", Key: "pd", Data: p.ID})
	}
	var nav []usecase.Button
	if page > 0 {
		nav = append(nav, usecase.Button{Label: "‹", Key: "pg", Data: strconv.Itoa(page - 1)})
	}
	if (page+1)*10 < len(items) {
		nav = append(nav, usecase.Button{Label: "›", Key: "pg", Data: strconv.Itoa(page + 1)})
	}
	if len(nav) > 0 {
		r.Row(nav...)
	}
	return r
}

func (h *Handler) fix(ctx context.Context, s *session, in usecase.MemoryInput) usecase.Reply {
	old, err := h.store.Preferences.Get(ctx, in.UserID, s.EditID)
	if err != nil {
		s.EditID = ""
		return memoryError(err)
	}
	if !usecase.ValidValue(old.Category, in.Text) {
		return usecase.Text("Введите короткое пожелание без личных или медицинских данных. Для времени используйте ЧЧ:ММ. /memory — выйти.")
	}
	if err = h.memory.Fix(ctx, in, old); err != nil {
		return memoryError(err)
	}
	s.EditID = ""
	r := h.preferences(ctx, in.UserID, 0)
	r.Text = "Исправлено: " + in.Text + "\n\n" + r.Text
	return r
}

func memoryError(err error) usecase.Reply {
	switch {
	case errors.Is(err, repo.ErrBookingNotFound):
		return usecase.Text(usecase.MissingBooking)
	case errors.Is(err, usecase.ErrInvalidValue):
		return usecase.Text("Введите постоянное пожелание для себя, без медицинских или личных сведений. /memory — выйти.")
	case errors.Is(err, repo.ErrPreferenceNotFound):
		return usecase.Text(usecase.MissingFact)
	default:
		return usecase.Text(usecase.Unavailable)
	}
}

func (h *Handler) fact(ctx context.Context, s *session, uid int64, action, id string) usecase.Reply {
	p, err := h.store.Preferences.Get(ctx, uid, id)
	if err != nil {
		return memoryError(err)
	}
	if action == "pe" {
		s.EditID = p.ID
		return usecase.Text("Введите новое значение вместо «" + p.Value + "». /memory — отмена.")
	}
	how := "delete"
	if action == "pf" {
		how = "forget"
	}
	err = h.memory.Remove(ctx, p, action == "pf")
	if err != nil {
		return memoryError(err)
	}
	s.EditID = ""
	h.booking.Log(uid, nil, "preference_forgotten", map[string]any{"pref_id": id, "how": how}, time.Now())
	r := h.preferences(ctx, uid, 0)
	r.Text = "Удалено\n\n" + r.Text
	return r
}

func (h *Handler) warning(ctx context.Context, uid int64, s *session) usecase.Reply {
	count, err := h.store.Bookings.CountActive(ctx, uid, time.Now())
	if err != nil {
		return memoryError(err)
	}
	s.ForgetCount = count
	s.ForgetNonce = ulid.Make().String()
	r := usecase.Text(fmt.Sprintf("Удалю всё, что помню о вас: пожелания и историю броней. Активных броней: %d — после очистки я не смогу их перенести или отменить", count))
	r.Row(usecase.Button{Label: "Удалить всё", Key: "fa", Data: s.ForgetNonce}, usecase.Button{Label: "Не удалять", Key: "fn", Data: s.ForgetNonce})
	return r
}

func (h *Handler) erase(ctx context.Context, s *session, uid int64, action, nonce string) usecase.Reply {
	if nonce == "" || s.ForgetNonce != nonce {
		return usecase.Text(usecase.Closed)
	}
	s.ForgetNonce = ""
	if action == "fn" {
		return usecase.Text("Память сохранена.")
	}
	count, err := h.store.Bookings.CountActive(ctx, uid, time.Now())
	if err != nil {
		return memoryError(err)
	}
	if count != s.ForgetCount {
		return h.warning(ctx, uid, s)
	}
	flush, stop := context.WithTimeout(ctx, 750*time.Millisecond)
	_ = h.events.Flush(flush)
	stop()
	if err := h.store.Eraser.EraseUser(ctx, uid); err != nil {
		return memoryError(err)
	}
	s.cleared = time.Now()
	s.Dialog = usecase.Dialog{}
	s.retry = nil
	s.clarification = ""
	return usecase.Text("Память очищена")
}
