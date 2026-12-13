package usecase

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/repo/memorytest"
)

func TestOneOffPreferencesRetainedThroughMove(t *testing.T) {
	b, m, c, user := fixture()
	ctx := t.Context()
	p := addPref(t, b.Store, "тихий зал", entity.Hall)
	m.intent.RequestNote = "детский стул"
	var d Dialog
	send(t, b, &d, user, "Забронируй на завтра, в этот раз нужен детский стул")
	key := d.Task.Booking.ID
	r := b.ExcludePreference(ctx, &d, d.Task, p.ID)
	if !strings.Contains(r.Text, "детский стул") || strings.Contains(r.Text, "тихий зал") {
		t.Fatal(r)
	}
	complete(t, b, &d, user, "farewell")
	if !strings.Contains(c.payload, "детский стул") || strings.Contains(c.payload, "тихий зал") {
		t.Fatal(c.payload)
	}
	row, err := b.Store.Bookings.Get(ctx, 1, key)
	if err != nil || !slices.Equal(row.Preferences, []string{"детский стул"}) {
		t.Fatal(row, err)
	}
	m.intent = Intent{Type: entity.Reschedule, ShiftMinutes: 60}
	r = send(t, b, &d, user, "Перенеси бронь на час позже")
	if !strings.Contains(r.Text, "детский стул") || strings.Contains(r.Text, "тихий зал") {
		t.Fatal(r)
	}
	prefs, _ := b.Store.Preferences.ListActive(ctx, 1)
	if len(prefs) != 1 || prefs[0].ID != p.ID {
		t.Fatal("one-off note became a permanent fact")
	}
}

func TestRepeatMoscowRestaurantInflectionAndDate(t *testing.T) {
	b, m, _, user := fixture()
	var d Dialog
	send(t, b, &d, user, "Забронируй столик в ресторане Сосны на завтра в 19:00 на двоих, телефон 70000000001")
	complete(t, b, &d, user, "farewell")
	for _, name := range []string{"Сосны", "Соснах", "в Соснах", "в «Соснах»"} {
		m.intent = Intent{Type: entity.Repeat, RestaurantName: name}
		r := b.HandleMessage(t.Context(), &d, user, input("Как в прошлый раз в Соснах"))
		if r.Text != "На какую дату?" {
			t.Fatalf("%s, stem=%s: %v", name, NormKey(name), r)
		}
		send(t, b, &d, user, "на субботу в 21:00")
		next := d.Task.Booking
		if next.Restaurant != "Сосны" || next.Phone != "70000000001" || next.Guests != 2 || next.StartsAt.In(Moscow).Weekday() != time.Saturday || next.StartsAt.In(Moscow).Hour() != 21 {
			t.Fatalf("%+v", next)
		}
	}
	m.intent = Intent{Type: entity.Reschedule, RestaurantName: "в ресторане", ShiftMinutes: 60}
	r := send(t, b, &d, user, "Перенеси встречу в ресторане на час позже")
	if !strings.Contains(r.Text, "19:00 → 20:00") {
		t.Fatal(r)
	}
	m.intent = Intent{Type: entity.Reschedule}
	r = b.HandleMessage(t.Context(), &d, user, input("Перенеси бронь"))
	if !strings.Contains(r.Text, "На какую дату") {
		t.Fatal(r)
	}
	send(t, b, &d, user, "на субботу в 21:00")
	if d.Task.Booking.StartsAt.In(Moscow).Weekday() != time.Saturday {
		t.Fatal("dropped target date")
	}
}

type gatedModel struct {
	*fakeModel
	approved      bool
	checked       bool
	before, after entity.BookingDraft
}

func (m *gatedModel) ValidateManual(_ context.Context, cat entity.PrefCategory, value string) (bool, error) {
	m.checked = true
	return m.approved, nil
}
func (m *gatedModel) JudgeExpected(_ context.Context, kind entity.TaskType, tr []TranscriptEntry, before, after entity.BookingDraft) (Outcome, error) {
	m.before, m.after = before, after
	return Outcome{StaffSpoke: true, Agreed: m.approved}, nil
}

func TestOutcomeUsesExpectedParamsEvenAfterStop(t *testing.T) {
	b, m, _, user := fixture()
	checked := &gatedModel{fakeModel: m, approved: true}
	b.Model = checked
	var d Dialog
	send(t, b, &d, user, "Забронируй стол")
	original := d.Task.Booking
	live, _ := b.Confirm(t.Context(), &d, user, d.Task.ID)
	for range live.Updates {
	}
	r := b.OnCallEnded(t.Context(), live, CallUpdate{EndReason: "cancelled", Transcript: []TranscriptEntry{{Role: RoleCallee, Text: "Подтверждаю на 19:00"}}})
	if !strings.Contains(r.Text, "подтверждена") || !checked.after.StartsAt.Equal(original.StartsAt) {
		t.Fatal(r)
	}
	checked.approved = false
	m.intent = Intent{Type: entity.Reschedule, ShiftMinutes: 60}
	send(t, b, &d, user, "Перенеси бронь на час позже")
	r = complete(t, b, &d, user, "farewell")
	if !strings.Contains(r.Text, "не подтверждён") || !checked.before.StartsAt.Equal(original.StartsAt) || checked.after.StartsAt.Sub(checked.before.StartsAt) != time.Hour {
		t.Fatal(r)
	}
	row, _ := b.Store.Bookings.Get(t.Context(), 1, original.ID)
	if !row.StartsAt.Equal(original.StartsAt) {
		t.Fatal("mismatched proposal changed booking")
	}
}

func TestManualChangeBeatsOlderExtraction(t *testing.T) {
	b, m, _, _ := fixture()
	ctx := t.Context()
	model := &gatedModel{fakeModel: m}
	mem := &MemoryUsecase{Preferences: b.Store.Preferences, Model: model, Threshold: .9}
	old := addPref(t, b.Store, "тихий зал", entity.Hall)
	for _, value := range []string{"у меня язва, готовьте на пару", "Сестра обычно любит стол у окна", "неподходящий текст"} {
		if err := mem.Fix(ctx, input(value), &old); !errors.Is(err, ErrInvalidValue) {
			t.Fatal(value, err)
		}
	}
	if !model.checked {
		t.Fatal("manual validator bypassed")
	}
	model.approved = true
	if err := mem.Fix(ctx, input("ТИХИЙ ЗАЛ"), &old); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Preferences.Get(ctx, 1, old.ID); err != nil {
		t.Fatal("duplicate replaced current version")
	}
	queued := input("я люблю веранду")
	if err := mem.Fix(ctx, input("второй этаж"), &old); err != nil {
		t.Fatal(err)
	}
	m.facts = []ExtractedFact{fact("веранду")}
	if saved, err := mem.process(ctx, []MemoryInput{queued}); err != nil || len(saved) > 0 {
		t.Fatal(saved, err)
	}
	rows, _ := mem.Preferences.ListActive(ctx, 1)
	if len(rows) != 1 || rows[0].Value != "второй этаж" {
		t.Fatal(rows)
	}
	queued = input("я люблю веранду")
	if err := mem.Remove(ctx, &rows[0], false); err != nil {
		t.Fatal(err)
	}
	if saved, err := mem.process(ctx, []MemoryInput{queued}); err != nil || len(saved) > 0 {
		t.Fatal(saved, err)
	}
	if saved, err := mem.process(ctx, []MemoryInput{input("я люблю веранду")}); err != nil || len(saved) != 1 {
		t.Fatal(saved, err)
	}
}

func TestMixedMessageUsesOnlySafeEvidence(t *testing.T) {
	b, m, _, _ := fixture()
	mem := &MemoryUsecase{Preferences: b.Store.Preferences, Model: m, Threshold: .9}
	m.facts = []ExtractedFact{fact("тихий зал")}
	m.facts[0].Evidence = "Я предпочитаю тихий зал"
	saved, err := mem.process(t.Context(), []MemoryInput{input("Я предпочитаю тихий зал. Сестра любит веранду.")})
	if err != nil || len(saved) != 1 || strings.Contains(saved[0].SourceQuote, "Сестра") {
		t.Fatal(saved, err)
	}
}

func TestConfirmationTimestampBeforeReservation(t *testing.T) {
	b, _, c, user := fixture()
	ctx := t.Context()
	events := StartEvents(ctx, b.Store.Events)
	b.Events = events
	var d Dialog
	send(t, b, &d, user, "Забронируй стол")
	key := d.Task.ID
	if err := b.Store.Calls.EnsureAtLeast(ctx, 1, 3); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	if live, r := b.ConfirmAt(ctx, &d, user, key, at); live != nil || r.Text != LimitText || c.calls != 0 {
		t.Fatal(r)
	}
	if err := events.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(memorytest.Events(b.Store), func(e entity.Event) bool { return e.Type == "task_confirmed" && e.TaskID == key && e.TS.Equal(at) }) {
		t.Fatal("missing click timestamp")
	}
}

func TestRejectTimeExceptionsAndThirdPartyDespiteModel(t *testing.T) {
	for _, text := range []string{"В эту пятницу мне удобно в 20:00, в другие дни время разное.", "Сестре всегда удобно ужинать в 19:30.", "На ближайшую субботу прошу в 19:30", "Моей сестре обычно удобно в 19:30"} {
		msg := input(text)
		f := fact("19:30")
		if strings.Contains(text, "20:00") {
			f = fact("20:00")
		}
		f.Category = entity.Time
		if ValidFact(f, msg.UserMessage) {
			t.Error("short evidence accepted", text)
		}
		f.Evidence = text
		if ValidFact(f, msg.UserMessage) {
			t.Error("full evidence accepted", text)
		}
	}
}

func TestRequestNoteCannotReintroduceExcludedPreference(t *testing.T) {
	b, m, _, user := fixture()
	p := addPref(t, b.Store, "тихий зал", entity.Hall)
	m.intent.RequestNote = "тихий зал"
	var d Dialog
	r := send(t, b, &d, user, "В этот раз тихий зал")
	if len(r.Rows) != 2 || strings.Count(r.Text, p.Value) != 1 {
		t.Fatal(r)
	}
	r = b.ExcludePreference(t.Context(), &d, d.Task, p.ID)
	if strings.Contains(r.Text, p.Value) || strings.Contains(d.Task.callContext(), p.Value) {
		t.Fatal("excluded fact reintroduced")
	}
}
