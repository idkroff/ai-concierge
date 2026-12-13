package usecase

import (
	"context"
	"strings"
	"testing"
	"time"

	"tg_bot/internal/domain/entity"
)

func TestParseSimple(t *testing.T) {
	for _, test := range []struct {
		text, date, clock string
		guests            uint32
	}{
		{"Забронируй столик в Пушкине на завтра в 19:00 на двоих", "tomorrow", "19:00", 2},
		{"Пожалуйста, закажи стол в баре «Маяк» на троих на пятницу в 20:15", "wd:5", "20:15", 3},
		{"Забронируйте столик в кафе «Два кота» на 05.01 на 4 человек на 9:15.", "d:05.01", "09:15", 4},
		{"Зарезервируй столик в Тануки на сегодня в 13:15 на одного +7 (000) 000-00-00", "today", "13:15", 1},
	} {
		got, ok := ParseSimple(test.text, time.Now())
		if !ok || got.Type != entity.NewBooking || got.NewDate != test.date || got.NewTime != test.clock || got.Guests != test.guests {
			t.Fatalf("%q => %+v", test.text, got)
		}
	}
	for _, text := range []string{"Спасибо", "Добрый день!", "Я всегда прошу тихий зал", "Сегодня хочется посидеть на веранде", "Обычно люблю стол у окна"} {
		if i, ok := ParseSimple(text, time.Now()); !ok || i.Type != entity.Other {
			t.Fatal(text)
		}
	}
	for _, text := range []string{"Я всегда прошу тихий зал, забронируй на завтра", "Перенеси бронь на час позже", "Отмени бронь", "Как в прошлый раз в Луне", "Забронируй столик в Пушкине на завтра в 19:00 на двоих, только на веранде", "Забронируй столик в Маяке на 30.02 в 15:00 на одного", "Я хочу уточнить время работы кафе", "Забронируй столик в Пушкине на завтра в 24:00 на двоих", "Хочу столик на семь вечера"} {
		if _, ok := ParseSimple(text, time.Now()); ok {
			t.Errorf("inference still required: %s", text)
		}
	}
}

type forbiddenModel struct {
	*fakeModel
	t *testing.T
}

func (m forbiddenModel) Parse(context.Context, string, time.Time) (*Intent, error) {
	m.t.Fatal("unexpected synchronous model call")
	return nil, nil
}

func TestExplicitDestinationAndConfirmation(t *testing.T) {
	b, m, c, user := fixture()
	b.Model = forbiddenModel{m, t}
	var d Dialog
	r := send(t, b, &d, user, "Забронируй столик в Тануки на завтра в 19:00 на двоих +7 (000) 000-00-00")
	if !strings.Contains(r.Text, "70000000000") || c.parses != 0 || c.calls != 0 || d.Task.Booking.Phone != "70000000000" {
		t.Fatal(r)
	}
	complete(t, b, &d, user, "farewell")
	if c.calls != 1 || strings.Contains(c.payload, "000-00") {
		t.Fatal("destination should appear only in the validated phone field")
	}
	for _, text := range []string{"Позвони +7 (000) 000-00-00 или 70000000000", "Набери 799900000001", "Позвони 71234567890", "Позвони x70000000000test"} {
		if r := b.HandleMessage(t.Context(), &d, user, input(text)); r.Confirmation || d.Task != nil {
			t.Fatalf("invalid number accepted: %s", text)
		}
	}
}

func TestVirtualRestaurantBooking(t *testing.T) {
	b, m, c, user := fixture()
	b.Model = forbiddenModel{m, t}
	var d Dialog
	phrase := "Забронируй столик в ресторане Сосны на завтра в 19:00 на двоих, телефон 70000000001"
	r := send(t, b, &d, user, phrase)
	row := d.Task.Booking
	if row.Restaurant != "Сосны" || row.Phone != "70000000001" || row.Guests != 2 || row.VenueType != "restaurant" || row.StartsAt.In(Moscow).Format("15:04") != "19:00" || !strings.Contains(r.Text, "Сосны") || !strings.Contains(r.Text, "2 гостя") || c.parses != 0 || c.calls != 0 {
		t.Fatal(row, r)
	}
	complete(t, b, &d, user, "farewell")
	if c.calls != 1 || strings.Contains(c.payload, "70000000001") {
		t.Fatal("destination should appear only in the validated phone field")
	}
}
