package bot

import (
	"context"
	"log"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	tele "gopkg.in/telebot.v3"

	"tg_bot/config"
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/quota"
	"tg_bot/internal/usecase"
)

const askPhoneText = "Привет! Я ИИ-консьерж. Звоню по поручению, бронирую столики и помогаю менять планы. Для начала поделитесь своим номером телефона кнопкой ниже."

type Handler struct {
	ctx      context.Context
	cfg      *config.Config
	store    *repo.Store
	users    *usecase.UserUsecase
	booking  *usecase.BookingUsecase
	memory   *usecase.MemoryUsecase
	events   *usecase.Events
	sessions sync.Map
	invited  atomic.Int64
}

// Serialize a single user's state transitions, independently of other chats.
type session struct {
	sync.Mutex
	usecase.Dialog
	call          *usecase.LiveCall
	retry         *usecase.Task
	clarification string
	deadline      time.Time
	cleared       time.Time
}

func NewHandler(ctx context.Context, cfg *config.Config, store *repo.Store, caller usecase.CallerClient, model usecase.Model) *Handler {
	h := &Handler{ctx: ctx, cfg: cfg, store: store, users: usecase.NewUserUsecase(store.Users)}
	h.events = usecase.StartEvents(ctx, store.Events)
	h.booking = &usecase.BookingUsecase{Store: store, Caller: caller, Model: model, Events: h.events, Enabled: cfg.MemoryEnabled}
	h.memory = &usecase.MemoryUsecase{Preferences: store.Preferences, Model: model, Events: h.events, Threshold: cfg.Threshold}
	return h
}

func (h *Handler) Wait() { h.events.Wait() }
func (h *Handler) session(uid int64) *session {
	value, _ := h.sessions.LoadOrStore(uid, &session{})
	return value.(*session)
}

func (h *Handler) Register(b *tele.Bot) {
	commands := []tele.Command{
		{Text: "start", Description: "Регистрация"},
		{Text: "help", Description: "Как пользоваться ботом"},
		{Text: "name", Description: "Имя для брони"},
		{Text: "interactive", Description: "Вопросы во время разговора"},
	}
	if h.cfg.MemoryEnabled {
		commands = append(commands, tele.Command{Text: "bookings", Description: "Мои будущие брони"}, tele.Command{Text: "memory", Description: "Посмотреть и изменить пожелания"}, tele.Command{Text: "forget", Description: "Очистить память"})
		h.memory.Notify = func(uid int64, p []entity.Preference) { h.notify(b, uid, p) }
		h.memory.Start(h.ctx, h.cfg.Shards, h.cfg.Queue, h.cfg.Debounce)
	}
	usecase.StartPurge(h.ctx, h.store.Eraser)
	for _, cmd := range []string{"/start", "/help", "/name", "/interactive", "/droplimits", "/bookings", "/memory", "/forget", tele.OnContact, tele.OnText, tele.OnCallback} {
		b.Handle(cmd, h.handle)
	}
	for _, key := range []string{"cf", "cx", "bs", "bk", "bp", "px", "ts", "pf", "pe", "pd", "pg", "fa", "fn", "ic", "rt", "stop"} {
		b.Handle(&tele.Btn{Unique: key}, h.handle)
	}
	if err := b.SetCommands(commands); err != nil {
		log.Println("telegram: command registration failed")
	}
}

func (h *Handler) help() string {
	s := "Напишите, кому и зачем позвонить. Например, «Позвони в кафе и узнай часы работы» или «Забронируй столик в Пушкине на завтра в 19:00 на двоих». Можно указать номер. Я позвоню только после подтверждения. Лимит — три звонка в сутки.\n\n/name Иван — имя для брони\n/interactive — вопросы во время звонка"
	if h.cfg.MemoryEnabled {
		s += "\n/bookings — будущие брони и история\n/memory — постоянные пожелания\n/forget — очистить память\n\nПримеры: «Перенеси бронь на час позже», «Отмени завтрашнюю бронь», «Как в прошлый раз в Пушкине на пятницу». Постоянные пожелания сохраняются автоматически, их можно забыть. Не указывайте данные других людей и сведения о здоровье."
	}
	return s
}

func askPhone(c tele.Context) error {
	kb := &tele.ReplyMarkup{ResizeKeyboard: true, OneTimeKeyboard: true}
	kb.Reply(kb.Row(kb.Contact("Поделиться номером телефона")))
	return c.Send(askPhoneText, kb)
}

var nonDigitRe = regexp.MustCompile(`\D`)

func normalizePhone(raw string) (string, bool) {
	d := nonDigitRe.ReplaceAllString(raw, "")
	if len(d) == 11 && d[0] == '8' {
		d = "7" + d[1:]
	} else if len(d) == 10 {
		d = "7" + d
	}
	return d, len(d) == 11 && d[0] == '7'
}

var nameRE = regexp.MustCompile(`^[\pL][\pL '-]{0,59}$`)

func (h *Handler) handle(c tele.Context) error {
	at := time.Now()
	cb := c.Callback()
	if cb != nil {
		_ = c.Respond()
	}
	if c.Sender() == nil || c.Chat() == nil || c.Message() == nil || c.Chat().Type != tele.ChatPrivate || c.Chat().ID != c.Sender().ID || c.Sender().ID <= 0 {
		return nil
	}
	uid := c.Sender().ID
	text := strings.TrimSpace(c.Text())
	var cmd string
	if words := strings.Fields(text); len(words) > 0 {
		cmd = words[0]
	}
	cmd, _, _ = strings.Cut(cmd, "@")
	var code string
	if cb == nil && cmd == "/start" && strings.HasPrefix(text, "/start ") {
		code = c.Message().Payload
	}
	if !h.allowed(uid, code) {
		return c.Send("Доступ к пилоту по приглашению. Откройте личную ссылку от организатора.")
	}
	if cmd != "/start" && h.cfg.AccessCode != "" && strings.Contains(text, h.cfg.AccessCode) {
		return c.Send("Откройте личную ссылку от организатора.")
	}
	s := h.session(uid)
	s.Lock()
	defer s.Unlock()
	if at.Before(s.cleared) {
		return nil
	}
	ctx, cancel := context.WithTimeout(h.ctx, 9*time.Second)
	defer cancel()
	var reply usecase.Reply
	prevTask := s.Task
	defer func() {
		if s.cleared.After(at) {
			return
		}
		kind := "other"
		if reply.Confirmation {
			kind = "confirmation_screen"
		}
		task := s.Task
		if cb != nil && task == nil {
			task = prevTask
		}
		h.booking.Log(uid, task, "response_latency_ms", map[string]any{"kind": kind, "ms": time.Since(at).Milliseconds()}, time.Now())
	}()
	if cb != nil {
		h.booking.Log(uid, s.Task, "button_pressed", map[string]any{"unique": cb.Unique}, at)
		if cb.Unique == "stop" && s.call != nil && cb.Data == s.call.Task.ID && s.call.Respond != nil {
			if err := s.call.Respond("", ""); err != nil {
				return c.Send("Не удалось остановить звонок.")
			}
			return c.Send("Запрос на завершение звонка отправлен.")
		}
	}
	if cb == nil && (strings.HasPrefix(text, "/") || s.EditID != "" || s.call != nil) && text != "" {
		h.booking.Log(uid, nil, "message_received", map[string]any{"len": len([]rune(text))}, at)
	}
	if cb == nil && cmd == "/help" {
		return c.Send(h.help())
	}
	if cb == nil && text != "" && !strings.HasPrefix(text, "/") && s.clarification != "" && s.call != nil {
		key := s.clarification
		s.clarification = ""
		if time.Now().After(s.deadline) || s.call.Respond == nil || s.call.Respond(key, text) != nil {
			return c.Send("Не удалось передать ответ. Возможно, время уточнения истекло.")
		}
		return c.Send("Передал ваш ответ на озвучивание.")
	}
	timeout := h.cfg.YDBTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	read, done := context.WithTimeout(ctx, timeout)
	user, err := h.users.EnsureUser(read, uid)
	done()
	ledger, _ := h.store.Calls.(*quota.Ledger)
	if err != nil {
		if ledger == nil || !ledger.Registered(uid) {
			return c.Send(usecase.Unavailable)
		}
		if cb != nil {
			if (cb.Unique != "cf" && cb.Unique != "cx") || s.Task == nil || s.Task.Type != entity.Other {
				return c.Send(usecase.Unavailable)
			}
			return h.callback(ctx, c, s, entity.User{UserID: uid}, &reply, at)
		}
		if s.call != nil || s.EditID != "" || s.Task != nil && s.Task.Slot != "" || !usecase.StandaloneRequest(text) {
			return c.Send(usecase.Unavailable)
		}
		fallback := *h.booking
		fallback.Enabled = false
		reply = fallback.HandleMessage(ctx, &s.Dialog, entity.User{UserID: uid}, usecase.MemoryInput{UserMessage: usecase.UserMessage{Text: text}, UserID: uid, At: at})
		if reply.Confirmation {
			reply.Text = "Память временно недоступна. Этот звонок не сохранится в истории.\n" + reply.Text
		}
		return sendReply(c, reply, false)
	}
	if cb == nil {
		if contact := c.Message().Contact; contact != nil {
			if contact.UserID != uid {
				return c.Send("Поделитесь своим номером через кнопку регистрации.")
			}
			phone, ok := normalizePhone(contact.PhoneNumber)
			if !ok {
				return c.Send("Не удалось распознать номер. Попробуйте ещё раз.")
			}
			if err := h.users.SavePhone(ctx, uid, phone); err != nil {
				return c.Send(usecase.Unavailable)
			}
			if ledger != nil {
				_ = ledger.Register(ctx, uid)
			}
			return c.Send("Номер сохранён.\n\n"+h.help(), &tele.ReplyMarkup{RemoveKeyboard: true})
		}
	}
	if user.Phone == "" {
		return askPhone(c)
	}
	if ledger != nil {
		_ = ledger.Register(ctx, uid)
	}
	if cb != nil {
		if !h.cfg.MemoryEnabled && cb.Unique != "cf" && cb.Unique != "cx" {
			return c.Send(usecase.Closed)
		}
		return h.callback(ctx, c, s, user, &reply, at)
	}
	switch cmd {
	case "/start":
		s.Dialog = usecase.Dialog{}
		s.retry = nil
		return c.Send(h.help())
	case "/name":
		name := strings.TrimSpace(c.Message().Payload)
		if name == "" {
			return c.Send("Текущее имя: " + user.Name + "\nЗадайте имя командой /name Иван.")
		}
		if !nameRE.MatchString(name) || usecase.Sensitive(name) {
			return c.Send("Укажите только имя, до 60 символов.")
		}
		if h.users.SaveName(ctx, uid, name) != nil {
			return c.Send(usecase.Unavailable)
		}
		reply = h.booking.SetName(ctx, &s.Dialog, name)
	case "/interactive":
		if h.users.SaveInteractiveMode(ctx, uid, !user.InteractiveMode) != nil {
			return c.Send(usecase.Unavailable)
		}
		if user.InteractiveMode {
			return c.Send("Интерактивный режим выключен.")
		}
		return c.Send("Интерактивный режим включён. Если во время звонка понадобится уточнение, ответьте в чате в течение 30 секунд.")
	case "/droplimits":
		if !h.cfg.AdminUsers[uid] {
			return c.Send("Команда недоступна.")
		}
		if h.store.Calls.Reset(ctx, uid) != nil {
			return c.Send(usecase.Unavailable)
		}
		return c.Send("Дневной лимит сброшен.")
	case "/bookings", "/memory", "/forget":
		if !h.cfg.MemoryEnabled {
			return c.Send("Память отключена.")
		}
		s.EditID = ""
		switch cmd {
		case "/bookings":
			reply = h.bookings(ctx, uid)
		case "/memory":
			reply = h.preferences(ctx, uid, 0)
		case "/forget":
			reply = h.warning(ctx, uid, s)
		}
	default:
		if text == "" || strings.HasPrefix(text, "/") {
			return c.Send(h.help())
		}
		in := usecase.MemoryInput{UserMessage: usecase.UserMessage{MessageID: c.Message().ID, Text: text}, UserID: uid, At: at}
		if s.EditID != "" {
			reply = h.fix(ctx, s, in)
		} else {
			if s.call != nil {
				return c.Send("Сейчас идёт звонок. Дождитесь его завершения.")
			}
			if h.cfg.MemoryEnabled {
				h.memory.Submit(in)
			}
			reply = h.booking.HandleMessage(ctx, &s.Dialog, user, in)
		}
	}
	return sendReply(c, reply, false)
}

func markup(r usecase.Reply) *tele.ReplyMarkup {
	kb := &tele.ReplyMarkup{}
	var rows []tele.Row
	for _, row := range r.Rows {
		var btns []tele.Btn
		for _, b := range row {
			btns = append(btns, kb.Data(b.Label, b.Key, b.Data))
		}
		rows = append(rows, kb.Row(btns...))
	}
	kb.Inline(rows...)
	return kb
}

// Keep a margin below the Telegram text limit, including for non-BMP
// characters. Prefer whole lines so an extended history stays readable.
func splitTelegramText(text string, limit int) (string, string) {
	units, cut := 0, 0
	for i, r := range text {
		units += utf16.RuneLen(r)
		if units > limit {
			if cut == 0 {
				cut = i
			}
			return text[:cut], text[cut:]
		}
		if r == '\n' && units > limit/2 {
			cut = i + 1
		}
	}
	return text, ""
}

func sendReply(c tele.Context, r usecase.Reply, edit bool) error {
	if r.Text == "" {
		return nil
	}
	chunk, rest := splitTelegramText(r.Text, 3900)
	if edit && rest == "" && len(r.Rows) <= 90 {
		return c.EditOrSend(r.Text, markup(r))
	}
	for rest != "" {
		if err := c.Send(chunk); err != nil {
			return err
		}
		chunk, rest = splitTelegramText(rest, 3900)
	}
	r.Text = chunk
	for len(r.Rows) > 90 {
		if err := c.Send(r.Text, markup(usecase.Reply{Rows: r.Rows[:90]})); err != nil {
			return err
		}
		r.Rows = r.Rows[90:]
		r.Text = "Продолжение"
	}
	if len(r.Rows) == 0 {
		return c.Send(r.Text)
	}
	return c.Send(r.Text, markup(r))
}
