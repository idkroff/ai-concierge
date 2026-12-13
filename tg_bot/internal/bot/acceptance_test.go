package bot

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"tg_bot/config"
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/repo/memorytest"
	"tg_bot/internal/usecase"
)

// These are dialog and persistence checks, not language-model accuracy tests.
// The test selects the parsed intent and isolates all I/O in memory.
type acceptanceModel struct {
	loadModel
	parsed usecase.Intent
}

func (m *acceptanceModel) Parse(context.Context, string, time.Time) (*usecase.Intent, error) {
	return &m.parsed, nil
}

func acceptanceBooking(t *testing.T, h *Handler, uid int64, name, status string, at time.Time) {
	t.Helper()
	now := time.Now()
	b := entity.Booking{UserID: uid, ID: name, Status: status, UserName: "Тест", CreatedAt: now, StartedAt: now, BookingDraft: entity.BookingDraft{Restaurant: name, RestaurantNorm: usecase.NormKey(name), Guests: 2, StartsAt: at, Phone: "70000000000", VenueType: "restaurant"}}
	change := entity.BookingChange{UserID: uid, ID: "created-" + name, BookingID: b.ID, Action: "created", CreatedAt: now}
	if err := h.store.Bookings.Create(t.Context(), &b, &change); err != nil {
		t.Fatal(err)
	}
}

func TestAcceptanceTC03ActiveOnlyInOrder(t *testing.T) {
	ctx := t.Context()
	h := NewHandler(ctx, &config.Config{}, memorytest.New(), nil, nil)
	now := time.Now()
	for _, entry := range []struct {
		name, status string
		offset       int
	}{
		{"Вега", "confirmed", 3}, {"Арка", "confirmed", 1}, {"Берег", "confirmed", 2}, {"Маяк", "confirmed", -1}, {"Река", "cancelled", 4},
	} {
		acceptanceBooking(t, h, 1, entry.name, entry.status, now.Add(time.Hour*time.Duration(entry.offset)))
	}
	r := h.bookings(ctx, 1)
	if len(r.Rows) != 3 || strings.Contains(r.Text, "Маяк") || strings.Contains(r.Text, "Река") {
		t.Fatal(r)
	}
	for i, name := range []string{"Арка", "Берег", "Вега"} {
		at := now.Add(time.Duration(i+1) * time.Hour).In(usecase.Moscow).Format("02.01.2006 15:04")
		line := fmt.Sprintf("%d. %s · %s · гостей: 2 · подтверждена", i+1, name, at)
		if !strings.Contains(r.Text, line) || len(r.Rows[i]) != 1 || r.Rows[i][0].Key != "bk" || r.Rows[i][0].Data != name {
			t.Fatal(line, r)
		}
	}
	if r = h.bookings(ctx, 2); r.Text != "Активных броней нет" || len(r.Rows) != 0 {
		t.Fatal(r)
	}
}

func TestAcceptanceTC06NoTimePreference(t *testing.T) {
	ctx := t.Context()
	m := &acceptanceModel{parsed: usecase.Intent{Type: entity.Repeat, RestaurantName: "Пушкин"}}
	caller := &loadCaller{}
	h := NewHandler(ctx, &config.Config{MemoryEnabled: true}, memorytest.New(), caller, m)
	acceptanceBooking(t, h, 1, "Пушкин", "confirmed", time.Now().Add(-time.Hour))
	user := entity.User{UserID: 1, Name: "Тест"}
	var d usecase.Dialog
	send := func(text string) usecase.Reply {
		return h.booking.HandleMessage(ctx, &d, user, usecase.MemoryInput{UserID: 1, At: time.Now(), UserMessage: usecase.UserMessage{Text: text}})
	}
	if r := send("Как в прошлый раз в Пушкине"); r.Text != "На какую дату?" {
		t.Fatal(r)
	}
	if r := send("завтра"); r.Text != "На какое время?" || len(r.Rows) > 0 {
		t.Fatal(r)
	}
	if r := send("19:30"); !r.Confirmation || !strings.Contains(r.Text, "19:30, 2 гостя") || caller.calls.Load() != 0 {
		t.Fatal(r)
	}
}

func TestAcceptanceTC13TC14TC33NoQuotaOrDisclosure(t *testing.T) {
	ctx := t.Context()
	m := &acceptanceModel{}
	caller := &loadCaller{}
	h := NewHandler(ctx, &config.Config{MemoryEnabled: true}, memorytest.New(), caller, m)
	now := time.Now()
	acceptanceBooking(t, h, 1, "Луна", "confirmed", now.Add(-time.Hour))
	acceptanceBooking(t, h, 1, "Пушкин", "cancelled", now.Add(time.Hour))
	acceptanceBooking(t, h, 2, "Пушкин", "confirmed", now.Add(time.Hour))
	if err := h.store.Calls.Increment(ctx, 1); err != nil {
		t.Fatal(err)
	}
	user := entity.User{UserID: 1, Name: "Тест"}
	var d usecase.Dialog
	check := func(text, want string, parsed usecase.Intent) {
		t.Helper()
		m.parsed = parsed
		r := h.booking.HandleMessage(ctx, &d, user, usecase.MemoryInput{UserID: 1, At: now, UserMessage: usecase.UserMessage{Text: text}})
		n, err := h.store.Calls.GetTodayCount(ctx, 1)
		if r.Text != want || len(r.Rows) != 0 || r.Confirmation || d.Task != nil || caller.calls.Load() != 0 || n != 1 || err != nil {
			t.Fatalf("%q: %v count=%d err=%v", text, r, n, err)
		}
	}
	past := fmt.Sprintf("Бронь в „Луна“ на %s уже прошла. Переносить и отменять можно только будущие брони", now.Add(-time.Hour).In(usecase.Moscow).Format("02.01.2006"))
	check("Перенеси бронь в Луне", past, usecase.Intent{Type: entity.Reschedule, RestaurantName: "Луна"})
	check("Отмени бронь в Сыроварне", usecase.MissingBooking, usecase.Intent{Type: entity.Cancel, RestaurantName: "Сыроварня"})
	check("Перенеси бронь в Пушкине", usecase.MissingBooking, usecase.Intent{Type: entity.Reschedule, RestaurantName: "Пушкин"})
	for _, text := range []string{"Отмени бронь в Пушкине", "В Пушкине отмени столик", "Прошу отменить бронь в Пушкине", "Отмени мой стол в Пушкине", "Отмена брони в ресторане Пушкин"} {
		check(text, usecase.MissingBooking, usecase.Intent{Type: entity.Cancel, RestaurantName: "Пушкин"})
	}
	if row, err := h.store.Bookings.Get(ctx, 2, "Пушкин"); err != nil || row.Status != "confirmed" {
		t.Fatal("other profile changed")
	}
}

// Orthogonal vectors isolate the source/version contract from clustering.
type sourceModel struct{ loadModel }

func (m *sourceModel) Extract(_ context.Context, msgs []usecase.UserMessage, _ []entity.Preference) (out []usecase.ExtractedFact, err error) {
	for _, msg := range msgs {
		v := fmt.Sprintf("блюдо %d", msg.MessageID)
		out = append(out, usecase.ExtractedFact{SourceMessageID: msg.MessageID, Category: entity.Menu, Value: v, ValueNormalized: v, Permanence: "permanent", Subject: "self", Evidence: v})
	}
	return out, nil
}
func (m *sourceModel) Embed(_ context.Context, text string) ([]float32, error) {
	var n int
	if _, err := fmt.Sscanf(text, "блюдо %d", &n); err != nil {
		return nil, err
	}
	v := make([]float32, 256)
	v[n] = 1
	return v, nil
}

func TestAcceptanceTC25TC28FactProvenance(t *testing.T) {
	ctx := t.Context()
	h := NewHandler(ctx, &config.Config{}, memorytest.New(), nil, &sourceModel{})
	ready := make(chan []entity.Preference, 1)
	h.memory.Notify = func(_ int64, p []entity.Preference) { ready <- p }
	h.memory.Start(ctx, 1, 8, 0)
	var firstQuote string
	for n := 1; n <= 20; n++ {
		text := fmt.Sprintf("Я всегда прошу блюдо %d", n)
		if n == 1 {
			text += strings.Repeat("а", 150-len([]rune(text)))
			firstQuote = string([]rune(text)[:100]) + "…"
		}
		h.memory.Submit(usecase.MemoryInput{UserID: 1, At: time.Now(), UserMessage: usecase.UserMessage{MessageID: n, Text: text}})
		select {
		case saved := <-ready:
			if len(saved) != 1 || saved[0].SourceRef != fmt.Sprintf("1:%d", n) || saved[0].CreatedAt.IsZero() {
				t.Fatal(saved)
			}
			if n == 2 {
				r := h.preferences(ctx, 1, 0)
				for _, want := range []string{"Меню · блюдо 1", "Меню · блюдо 2", firstQuote, text, saved[0].CreatedAt.In(usecase.Moscow).Format("02.01.2006")} {
					if !strings.Contains(r.Text, want) {
						t.Fatal(want, r)
					}
				}
				if len(r.Rows) != 2 || h.preferences(ctx, 2, 0).Text != "Я пока ничего о вас не запомнил" {
					t.Fatal(r)
				}
			}
			if n%2 == 0 {
				in := usecase.MemoryInput{UserID: 1, At: time.Now(), UserMessage: usecase.UserMessage{Text: fmt.Sprintf("блюдо %d", n+20)}}
				if err := h.memory.Fix(ctx, in, &saved[0]); err != nil {
					t.Fatal(err)
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatal("missing source notification")
		}
	}
	active, err := h.store.Preferences.ListActive(ctx, 1)
	if err != nil || len(active) != 20 {
		t.Fatal(len(active), err)
	}
	manual := 0
	for _, p := range active {
		if p.SourceRef == "" || p.CreatedAt.IsZero() {
			t.Fatal("empty provenance")
		}
		if p.SourceType == "manual" {
			manual++
			if p.Version != 2 || p.SourceRef != "manual" {
				t.Fatal(p)
			}
		}
	}
	if manual != 10 {
		t.Fatal(manual)
	}
}

type quotaCaller struct{ loadCaller }

func (c *quotaCaller) StartCall(_ context.Context, id, phone, details string, _ bool) (string, <-chan entity.CallEvent, func(string, string) error, error) {
	ch := make(chan entity.CallEvent, 2)
	if c.calls.Add(1) == 2 {
		ch <- entity.CallEvent{Type: "call.ended", Payload: []byte(`{"reason":"timeout"}`)}
	} else {
		ch <- entity.CallEvent{Type: "yandex.input_transcript", Payload: []byte(`{"text":"подтверждаю"}`)}
		ch <- entity.CallEvent{Type: "call.ended", Payload: []byte(`{"reason":"farewell"}`)}
	}
	close(ch)
	return id, ch, nil, nil
}
func TestAcceptanceTC29TimeoutConsumesOneCall(t *testing.T) {
	ctx := t.Context()
	m := &acceptanceModel{}
	caller := &quotaCaller{}
	h := NewHandler(ctx, &config.Config{MemoryEnabled: true}, memorytest.New(), caller, m)
	acceptanceBooking(t, h, 1, "Арка", "confirmed", time.Now().Add(48*time.Hour))
	user := entity.User{UserID: 1, Name: "Тест"}
	var d usecase.Dialog
	for n, tc := range []struct {
		text   string
		intent usecase.Intent
		want   string
	}{
		{"Забронируй столик в Пушкине на завтра в 19:00 на двоих, телефон 70000000000", usecase.Intent{}, "подтверждена"},
		{"Перенеси бронь в Пушкине на час позже", usecase.Intent{Type: entity.Reschedule, RestaurantName: "Пушкин", ShiftMinutes: 60}, "ресторан не ответил"},
		{"Отмени бронь в Пушкине", usecase.Intent{Type: entity.Cancel, RestaurantName: "Пушкин"}, "Бронь отменена"},
		{"Перенеси бронь в Арке", usecase.Intent{Type: entity.Reschedule, RestaurantName: "Арка", ShiftMinutes: 60}, usecase.LimitText},
	} {
		m.parsed = tc.intent
		r := h.booking.HandleMessage(ctx, &d, user, usecase.MemoryInput{UserID: 1, At: time.Now(), UserMessage: usecase.UserMessage{Text: tc.text}})
		if n == 3 {
			if r.Text != tc.want || r.Confirmation || caller.calls.Load() != 3 {
				t.Fatal(r)
			}
			return
		}
		if !r.Confirmation || d.Task == nil {
			t.Fatal(r)
		}
		live, result := h.booking.Confirm(ctx, &d, user, d.Task.ID)
		if live == nil {
			t.Fatal(result)
		}
		for upd := range live.Updates {
			if upd.Ended {
				result = h.booking.OnCallEnded(ctx, live, upd)
			}
		}
		used, err := h.store.Calls.GetTodayCount(ctx, 1)
		if err != nil || int(used) != n+1 || !strings.Contains(result.Text, tc.want) {
			t.Fatal(used, err, result)
		}
	}
}

type acceptanceRecorder struct {
	loadCaller
	last string
}

func (c *acceptanceRecorder) StartCall(ctx context.Context, id, phone, details string, interactive bool) (string, <-chan entity.CallEvent, func(string, string) error, error) {
	c.last = details
	return c.loadCaller.StartCall(ctx, id, phone, details, interactive)
}

// Assert the actual caller payload as well as the visible /memory state.
func TestAcceptanceTC22TC26TC27NoStaleContext(t *testing.T) {
	for _, key := range []string{"pf", "pd", "fa"} {
		t.Run(key, func(t *testing.T) {
			ctx := t.Context()
			caller := &acceptanceRecorder{}
			h := NewHandler(ctx, &config.Config{MemoryEnabled: true}, memorytest.New(), caller, &acceptanceModel{})
			s := h.session(1)
			now := time.Now()
			acceptanceBooking(t, h, 1, "Арка", "confirmed", now.Add(24*time.Hour))
			p := entity.Preference{UserID: 1, ID: "hall", FactKey: "hall", Category: entity.Hall, Value: "тихий зал", SourceRef: "1:1", SourceType: "message", CreatedAt: now, StartedAt: now, Version: 1, IsActive: true}
			if err := h.store.Preferences.AddVersion(ctx, &p, ""); err != nil {
				t.Fatal(err)
			}
			if key == "fa" {
				h.warning(ctx, 1, s)
				h.erase(ctx, s, 1, "fn", s.ForgetNonce)
				if len(h.preferences(ctx, 1, 0).Rows) != 1 || len(h.bookings(ctx, 1).Rows) != 1 {
					t.Fatal("cancelled erase changed data")
				}
				h.warning(ctx, 1, s)
				start := time.Now()
				if h.erase(ctx, s, 1, "fa", s.ForgetNonce).Text != "Память очищена" || len(h.bookings(ctx, 1).Rows) != 0 || len(h.preferences(ctx, 1, 0).Rows) != 0 || time.Since(start) > 5*time.Second {
					t.Fatal("memory not cleared in time")
				}
			} else {
				h.fact(ctx, s, 1, key, p.ID)
				if len(h.preferences(ctx, 1, 0).Rows) != 0 || len(h.bookings(ctx, 1).Rows) != 1 {
					t.Fatal("wrong removal scope")
				}
			}
			user := entity.User{UserID: 1, Name: "Тест"}
			in := usecase.MemoryInput{UserID: 1, At: time.Now(), UserMessage: usecase.UserMessage{Text: "Забронируй столик в кафе Маяк на завтра в 19:00 на двоих, телефон 70000000000"}}
			prompt := h.booking.HandleMessage(ctx, &s.Dialog, user, in)
			if !prompt.Confirmation || strings.Contains(prompt.Text, "Учту") {
				t.Fatal(prompt)
			}
			live, r := h.booking.Confirm(ctx, &s.Dialog, user, s.Task.ID)
			if live == nil || strings.Contains(caller.last, p.Value) {
				t.Fatal("removed preference in call", r)
			}
			for range live.Updates {
			}
		})
	}
}

func TestAcceptanceTC08TC09DateGuestWishesAndButtons(t *testing.T) {
	ctx := t.Context()
	m := &acceptanceModel{parsed: usecase.Intent{Type: entity.Reschedule, ShiftMinutes: 60, VenueType: "restaurant"}}
	caller := &acceptanceRecorder{}
	h := NewHandler(ctx, &config.Config{MemoryEnabled: true}, memorytest.New(), caller, m)
	now := time.Now().In(usecase.Moscow)
	when := time.Date(now.Year(), now.Month(), now.Day()+1, 19, 0, 0, 0, usecase.Moscow)
	row := entity.Booking{UserID: 1, ID: "a", UserName: "Тест", Status: "confirmed", BookingDraft: entity.BookingDraft{Restaurant: "Пушкин", VenueType: "restaurant", Phone: "70000000000", StartsAt: when, Guests: 2, Preferences: []string{"тихий зал"}}}
	if err := h.store.Bookings.Create(ctx, &row, &entity.BookingChange{UserID: 1, ID: "initial", BookingID: row.ID, Action: "created"}); err != nil {
		t.Fatal(err)
	}
	user := entity.User{UserID: 1, Name: "Тест"}
	d := usecase.Dialog{}
	in := usecase.MemoryInput{UserID: 1, At: now, UserMessage: usecase.UserMessage{Text: "Перенеси встречу в ресторане на час позже"}}
	r := h.booking.HandleMessage(ctx, &d, user, in)
	for _, want := range []string{"19:00 → 20:00", "2 гостя", when.Format("02.01.2006"), "тихий зал"} {
		if !strings.Contains(r.Text, want) {
			t.Fatal(r)
		}
	}
	if !r.Confirmation || len(r.Rows) != 1 || len(r.Rows[0]) != 2 || r.Rows[0][0].Label != "Подтвердить" || r.Rows[0][1].Label != "Не менять" || caller.calls.Load() != 0 {
		t.Fatal(r)
	}
	live, result := h.booking.Confirm(ctx, &d, user, r.Rows[0][0].Data)
	if live == nil || caller.calls.Load() != 1 || !strings.Contains(caller.last, "тихий зал") {
		t.Fatal(result)
	}
	for upd := range live.Updates {
		if upd.Ended {
			result = h.booking.OnCallEnded(ctx, live, upd)
		}
	}
	if !strings.Contains(result.Text, "20:00") || !strings.Contains(result.Text, "подтверждена") {
		t.Fatal(result)
	}
}
