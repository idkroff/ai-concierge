package bot

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/memorytest"
	"tg_bot/internal/repo/quota"
	"tg_bot/internal/usecase"
)

// Exercise Telebot's real command dispatch, payload parsing, callback routing,
// HTTP serialization and background notification delivery. loadSetup always
// runs with the deterministic model and a local Telegram API in these tests.
type conversation struct {
	*loadHarness
	t   *testing.T
	uid int64
	seq int
}

func chatTest(t *testing.T) *conversation {
	l := loadSetup(t, true, false, 5*time.Millisecond)
	t.Cleanup(func() {
		if l.api.bad.Load() != 0 {
			t.Errorf("%d Telegram request errors", l.api.bad.Load())
		}
	})
	return &conversation{loadHarness: l, t: t, uid: 401}
}

func (c *conversation) last(contains string) loadReply {
	c.t.Helper()
	r, _ := c.api.last(c.uid)
	if !strings.Contains(r.text, contains) {
		c.t.Fatalf("want %q, got %q", contains, r.text)
	}
	for _, data := range r.data {
		if len(data) > 64 {
			c.t.Fatalf("oversized callback %q", data)
		}
	}
	return r
}

func (c *conversation) message(text, want string) loadReply {
	c.t.Helper()
	c.seq++
	c.send(c.uid, c.seq, text)
	return c.last(want)
}

func (c *conversation) contact(id int64, phone string) {
	c.seq++
	msg := &tele.Message{ID: c.seq, Sender: &tele.User{ID: c.uid}, Chat: &tele.Chat{Type: tele.ChatPrivate, ID: c.uid}, Contact: &tele.Contact{UserID: id, PhoneNumber: phone}}
	c.tg.ProcessUpdate(tele.Update{ID: c.seq, Message: msg})
}

func (c *conversation) click(data, want string) loadReply {
	c.t.Helper()
	c.press(c.t, c.uid, data)
	return c.last(want)
}

func (c *conversation) done(want string) loadReply {
	c.t.Helper()
	s := c.h.session(c.uid)
	loadUntil(c.t, 3*time.Second, func() bool { s.Lock(); defer s.Unlock(); return s.call == nil })
	return c.last(want)
}

func (c *conversation) signup() {
	c.t.Helper()
	c.message("/start", "номером телефона")
	c.contact(c.uid, "+7 000 000-00-00")
	c.last("Номер сохранён")
	c.message("/name Анна", "Имя сохранено")
}

func TestE2EInviteContactAndPermissions(t *testing.T) {
	c := chatTest(t)
	c.h.cfg.AccessCode = "private_test_invite"
	c.message("/start", "приглашению")
	c.message("private_test_invite", "приглашению")
	c.message("/start wrong", "приглашению")
	c.message("/start private_test_invite extra", "приглашению")
	c.message(loadCases[0].text, "приглашению")
	if c.model.parses.Load() != 0 || c.model.extracts.Load() != 0 {
		t.Fatal("unapproved user reached the model")
	}
	c.message("/start private_test_invite", "номером телефона")
	c.contact(c.uid+1, "70000000000")
	c.last("своим номером")
	c.message(loadCases[0].text, "номером телефона")
	c.signup()
	c.message("/name", "Анна")
	c.message("/interactive", "включён")
	c.message("/droplimits", "недоступна")
	c.h.cfg.AdminUsers = map[int64]bool{c.uid: true}
	c.message("/droplimits", "сброшен")
	c.uid++
	c.message("/start private_test_invite", "приглашению")
	c.message("/memory", "приглашению")
	if c.model.parses.Load() != 0 || c.model.extracts.Load() != 0 || c.caller.calls.Load() != 0 {
		t.Fatal("registration or commands called a provider")
	}
}

func TestE2EBookingRepeatCancelAndQuota(t *testing.T) {
	c := chatTest(t)
	c.signup()
	r := c.message(loadCases[0].text, "Забронировать")
	stale := r.data["cf"]
	c.click(r.data["cx"], "Изменений нет")
	c.click(stale, usecase.Closed)
	r = c.message(loadCases[0].text, "Анна")
	c.click(stale, usecase.Closed)
	if c.caller.calls.Load() != 0 {
		t.Fatal("stale confirmation dialed")
	}
	c.press(t, c.uid, r.data["cf"])
	result := c.done("подтверждена")
	if result.data["ic"] == "" {
		t.Fatal("calendar action missing")
	}
	r = c.message(loadCases[6].text, "2 гостя")
	c.press(t, c.uid, r.data["cf"])
	c.done("подтверждена")
	r = c.message(loadCases[2].text, "Какую бронь?")
	r = c.click(r.data["bs"], "19:00 → 20:00")
	c.click(r.data["cx"], "Изменений нет")
	r = c.message(loadCases[4].text, "Какую бронь?")
	r = c.click(r.data["bs"], "Отменить бронь")
	c.click(r.data["cx"], "Изменений нет")
	r = c.message(loadCases[4].text, "Какую бронь?")
	r = c.click(r.data["bs"], "Отменить бронь")
	c.press(t, c.uid, r.data["cf"])
	c.done("Бронь отменена")
	c.message(loadCases[2].text, usecase.LimitText)
	r = c.message("/bookings", "подтверждена")
	c.click(r.data["bk"], "Анна")
	active, err := c.h.store.Bookings.ListActive(t.Context(), c.uid, time.Now())
	if err != nil || len(active) != 1 || c.caller.calls.Load() != 3 {
		t.Fatal(err, len(active), c.caller.calls.Load())
	}
}

func TestE2ETC33ForeignIDsAndMemoryControls(t *testing.T) {
	c := chatTest(t)
	c.signup()
	owner := c.uid
	c.message(loadPreference, "Принял")
	loadUntil(t, time.Second, func() bool { return c.api.notice(owner).data["pf"] != "" })
	forget := c.api.notice(owner).data["pf"]
	memory := c.message("/memory", "тихий зал")
	r := c.message(loadCases[0].text, "Учту: тихий зал")
	r = c.click(r.data["px"], "Забронировать")
	if strings.Contains(r.text, "тихий зал") {
		t.Fatal("preference not excluded")
	}
	c.press(t, owner, r.data["cf"])
	c.done("подтверждена")
	details := c.message("/bookings", "Ваши брони").data["bk"]
	confirm := c.message(loadCases[4].text, "Отменить бронь").data["cf"]
	c.uid++
	c.signup()
	for range 5 {
		c.message(loadCases[4].text, usecase.MissingBooking)
	}
	for _, key := range []string{memory.data["pe"], memory.data["pd"], forget} {
		c.click(key, usecase.MissingFact)
	}
	c.click(details, usecase.MissingBooking)
	c.click(confirm, usecase.Closed)
	if c.caller.calls.Load() != 1 {
		t.Fatal("foreign confirmation dialed")
	}
	c.uid = owner
	c.click(details, "подтверждена")
	c.click(memory.data["pe"], "Введите новое")
	c.message("у меня аллергия на орехи", "без личных")
	c.message("второй этаж", "исправлено вручную")
	r = c.message("/memory", "второй этаж")
	c.click(r.data["pd"], "Удалено")
	c.message("/memory", "ничего")
	c.message("/forget", "Активных броней: 1")
	w := c.last("Активных броней: 1")
	c.click(w.data["fn"], "сохранена")
	c.click(w.data["fa"], usecase.Closed)
	w = c.message("/forget", "Активных броней: 1")
	c.click(w.data["fa"], "Память очищена")
	c.click(confirm, usecase.Closed)
	c.click(details, usecase.MissingBooking)
	c.message("/bookings", "Активных броней нет")
	r = c.message(loadCases[0].text, "Забронировать")
	if strings.Contains(r.text, "Учту") || c.caller.calls.Load() != 1 {
		t.Fatal("deleted context returned")
	}
}

type controlledCall struct {
	*loadCaller
	stream  chan entity.CallEvent
	answers chan [2]string
}

func (c *controlledCall) StartCall(_ context.Context, id, phone, details string, interactive bool) (string, <-chan entity.CallEvent, func(string, string) error, error) {
	c.calls.Add(1)
	return id, c.stream, func(key, answer string) error { c.answers <- [2]string{key, answer}; return nil }, nil
}

func TestE2EDoubleConfirmInteractiveAndEraseDuringCall(t *testing.T) {
	c := chatTest(t)
	c.signup()
	control := &controlledCall{loadCaller: c.caller, stream: make(chan entity.CallEvent, 4), answers: make(chan [2]string, 2)}
	c.h.booking.Caller = control
	c.message("/interactive", "включён")
	r := c.message(loadCases[0].text, "Забронировать")
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() { c.press(t, c.uid, r.data["cf"]) })
	}
	wg.Wait()
	if c.caller.calls.Load() != 1 {
		t.Fatalf("started %d calls", c.caller.calls.Load())
	}
	control.stream <- entity.CallEvent{Type: "clarification.request", Payload: []byte(`{"clarification_id":"key", "question":"Какой зал?"}`)}
	loadUntil(t, time.Second, func() bool { last, _ := c.api.last(c.uid); return strings.Contains(last.text, "Какой зал?") })
	c.message("Основной", "Передал")
	if answer := <-control.answers; answer != [2]string{"key", "Основной"} {
		t.Fatal(answer)
	}
	w := c.message("/forget", "Активных броней: 0")
	c.click(w.data["fa"], "Память очищена")
	control.stream <- entity.CallEvent{Type: "yandex.input_transcript", Payload: []byte(`{"text":"Бронь подтверждаю"}`)}
	control.stream <- entity.CallEvent{Type: "call.ended", Payload: []byte(`{"reason":"farewell"}`)}
	close(control.stream)
	c.done("Память очищена")
	c.message("/bookings", "Активных броней нет")
	if tr := memorytest.Transcripts(c.h.store, c.uid); len(tr) > 0 {
		t.Fatal("transcript reappeared")
	}
	if count, _ := c.h.store.Calls.GetTodayCount(t.Context(), c.uid); count != 1 {
		t.Fatal(count)
	}
}

type unavailableUsers struct {
	repo.UserRepository
	down *atomic.Bool
}

func (u unavailableUsers) Get(ctx context.Context, id int64) (entity.User, error) {
	if u.down.Load() {
		return entity.User{}, errors.New("offline")
	}
	return u.UserRepository.Get(ctx, id)
}

type unavailableCalls struct {
	repo.UsedCallsRepository
	down *atomic.Bool
}

func (q unavailableCalls) GetTodayCount(ctx context.Context, id int64) (uint32, error) {
	if q.down.Load() {
		return 0, errors.New("offline")
	}
	return q.UsedCallsRepository.GetTodayCount(ctx, id)
}

func TestE2ETC32DegradedMode(t *testing.T) {
	c := chatTest(t)
	down := &atomic.Bool{}
	ctx := t.Context()
	remote := c.h.store.Calls
	ledger, err := quota.New(unavailableCalls{remote, down}, t.TempDir(), "testing")
	if err != nil {
		t.Fatal(err)
	}
	c.h.store.Calls = ledger
	c.h.users = usecase.NewUserUsecase(unavailableUsers{c.h.store.Users, down})
	c.signup()
	down.Store(true)
	for _, cmd := range []string{"/memory", "/bookings", "/forget", loadCases[2].text, loadCases[4].text, loadCases[6].text} {
		c.message(cmd, usecase.Unavailable)
	}
	c.uid++
	c.message(loadCases[0].text, usecase.Unavailable)
	c.uid--
	if c.caller.calls.Load() > 0 {
		t.Fatal("unsafe degradation")
	}
	r := c.message(loadCases[0].text, "не сохранится")
	c.press(t, c.uid, r.data["cf"])
	c.done("Звонок завершён")
	down.Store(false)
	c.message("/bookings", "Активных броней нет")
	n, err := remote.GetTodayCount(ctx, c.uid)
	if err != nil || n != 1 {
		t.Fatalf("quota did not reconcile: %d %v", n, err)
	}
}

func TestCalendarEscaping(t *testing.T) {
	b := entity.Booking{ID: "booking", BookingDraft: entity.BookingDraft{Restaurant: "Тест;\r\nBEGIN:VEVENT", Address: "Москва, " + strings.Repeat("улица ", 15), StartsAt: time.Date(2030, 1, 1, 20, 0, 0, 0, usecase.Moscow)}}
	doc := calendar(b)
	bytes, err := io.ReadAll(doc.FileReader)
	if err != nil {
		t.Fatal(err)
	}
	data := string(bytes)
	if !strings.Contains(data, "DTSTART:20300101T170000Z") || !strings.Contains(data, "TRIGGER:-PT1H") || strings.Count(data, "\r\nBEGIN:VEVENT") != 1 || !strings.Contains(data, "Москва\\,") {
		t.Fatal(data)
	}
	for _, line := range strings.Split(data, "\r\n") {
		if len(line) > 75 {
			t.Fatal(line)
		}
	}
}
