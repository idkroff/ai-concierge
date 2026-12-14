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

// The recording adapter never opens a socket. Its /parse fallback returns a
// different destination, so an accidental lookup cannot pass unnoticed.
type directRecorder struct {
	*fakeCaller
	destination string
}

func (c *directRecorder) StartCall(ctx context.Context, key, number, details string, interactive bool) (string, <-chan entity.CallEvent, func(string, string) error, error) {
	c.destination = number
	return c.fakeCaller.StartCall(ctx, key, number, details, interactive)
}

func TestDirectQuestionAndBooking(t *testing.T) {
	for _, tc := range []struct {
		label, text, number, goal string
		kind                      entity.TaskType
	}{
		{"question-middle", "Позвони по номеру +7 (991) 000-00-00 и спроси, до скольких сегодня работает ресторан", "79910000000", "до скольких сегодня работает ресторан", entity.Other},
		{"question-tail", "Спроси, до скольких сегодня работает ресторан, по номеру 8 (991) 000-00-00", "79910000000", "до скольких сегодня работает ресторан", entity.Other},
		{"question-front", "+7 (991) 000-00-00, уточни время работы", "79910000000", "уточни время работы", entity.Other},
		{"question-unicode", "Позвони по номеру +7\u00a0(991)\u202f000‑00‑00 и спроси, до скольких работает ресторан", "79910000000", "до скольких работает ресторан", entity.Other},
		{"question-plain", "До скольких сегодня открыто кафе? Телефон: 79910000000", "79910000000", "До скольких сегодня открыто кафе?", entity.Other},
		{"question-pasted", "До скольких сегодня открыто кафе? Телефон: +7\u00a0(991)\u202f000‑00‑00", "79910000000", "До скольких сегодня открыто кафе?", entity.Other},
		{"booking-middle", "Забронируй столик в ресторане Сосны по номеру +7 (991) 000-00-00 на завтра в 19:00 на двоих", "79910000000", "Забронируй столик", entity.NewBooking},
		{"booking-tail", "Забронируй столик в ресторане Сосны на завтра в 19:00 на двоих, телефон 8 (991) 000-00-00", "79910000000", "Забронируй столик", entity.NewBooking},
		{"local-alias", "Позвони по номеру 70000000000 и уточни время работы", "70000000000", "уточни время работы", entity.Other},
		{"operator-alias", "Позвони и уточни время работы, номер 70000000001", "70000000001", "уточни время работы", entity.Other},
	} {
		t.Run(tc.label, func(t *testing.T) {
			b, m, fake, user := fixture()
			m.intent = Intent{Type: entity.Other}
			m.result = Outcome{StaffSpoke: true, Summary: "Сегодня открыто до 22:00."}
			reject := "Не звонить"
			if tc.kind == entity.NewBooking {
				reject = "Не бронировать"
				b.Model = forbiddenModel{m, t}
				m.result = Outcome{StaffSpoke: true, Agreed: true}
			}
			caller := &directRecorder{fakeCaller: fake}
			b.Caller = caller
			var d Dialog
			preview := func() string {
				t.Helper()
				r := b.HandleMessage(t.Context(), &d, user, input(tc.text))
				if !r.Confirmation || d.Task == nil || d.Task.Type != tc.kind || d.Task.Booking.Phone != tc.number || strings.Count(r.Text, tc.number) != 1 || caller.parses != 0 || caller.calls != 0 {
					t.Fatal("wrong preview, premature dialing or unintended directory lookup")
				}
				if tc.kind == entity.Other && !strings.Contains(r.Text, tc.goal) {
					t.Fatal("question lost from preview")
				}
				if tc.kind == entity.NewBooking && (!strings.Contains(r.Text, "Сосны") || !strings.Contains(r.Text, "19:00") || !strings.Contains(r.Text, "2 гостя")) {
					t.Fatal("incomplete booking")
				}
				if len(r.Rows) != 1 || len(r.Rows[0]) != 2 {
					t.Fatal("missing confirmation controls")
				}
				yes, no := r.Rows[0][0], r.Rows[0][1]
				if yes.Key != "cf" || yes.Label != "Подтвердить" || no.Key != "cx" || no.Label != reject || yes.Data != d.Task.ID || no.Data != d.Task.ID {
					t.Fatal("controls not bound to task")
				}
				return yes.Data
			}
			stale := preview()
			// The Telegram cx callback clears the current task. Exercise the resulting
			// state here without importing or calling Telegram.
			d.Task = nil
			if live, r := b.Confirm(t.Context(), &d, user, stale); live != nil || r.Text != Closed {
				t.Fatal("cancelled task could be confirmed")
			}
			if n, err := b.Store.Calls.GetTodayCount(t.Context(), user.UserID); err != nil || n != 0 || caller.calls != 0 {
				t.Fatal("decline consumed quota")
			}
			current := preview()
			if current == stale {
				t.Fatal("reused a cancelled task ID")
			}
			outcome := complete(t, b, &d, user, "farewell")
			if caller.calls != 1 || caller.parses != 0 || caller.destination != tc.number || caller.request != current || !strings.Contains(caller.payload, tc.goal) || strings.Contains(digitsOnly.ReplaceAllString(caller.payload, ""), tc.number) {
				t.Fatal("wrong destination, lost task or phone leaked into spoken instructions")
			}
			if tc.kind == entity.Other && !strings.Contains(outcome.Text, m.result.Summary) {
				t.Fatal("missing answer to ordinary question")
			}
			if tc.kind == entity.NewBooking && !strings.Contains(outcome.Text, "подтверждена") {
				t.Fatal("missing booking result")
			}
			if live, _ := b.Confirm(t.Context(), &d, user, current); live != nil || caller.calls != 1 {
				t.Fatal("replay dialed again")
			}
			if n, err := b.Store.Calls.GetTodayCount(t.Context(), user.UserID); err != nil || n != 1 {
				t.Fatal("wrong final quota")
			}
		})
	}
}

func TestPastedTelephoneSeparators(t *testing.T) {
	for _, number := range []string{"+7\u00a0(991)\u202f000‑00‑00", "8 (991) 000–00–00", "+7\u2009991\u2009000\u200900\u200900"} {
		got, rest, bad := explicitDestination("Позвони по номеру\u00a0" + number + " и уточни время работы")
		if bad || got != "79910000000" || rest != "Позвони и уточни время работы" {
			t.Error("pasted number or surrounding purpose not recognized")
		}
		if _, _, bad = explicitDestination("Позвони " + number + " или 70000000001"); !bad {
			t.Error("multiple numbers were not rejected")
		}
	}
}

func TestOrdinaryQuestionUsesDirectoryOnlyWithoutNumber(t *testing.T) {
	b, m, base, user := fixture()
	m.intent = Intent{Type: entity.Other, RestaurantName: "Пушкин"}
	m.result = Outcome{StaffSpoke: true, Summary: "Ресторан работает до 22:00."}
	caller := &directRecorder{fakeCaller: base}
	b.Caller = caller
	var d Dialog
	r := send(t, b, &d, user, "Позвони в Пушкин и спроси, до скольких сегодня работает ресторан")
	if caller.parses != 1 || caller.calls != 0 || d.Task.Type != entity.Other || !strings.Contains(r.Text, "Позвонить?") {
		t.Fatal("expected directory lookup and a question preview only")
	}
	result := complete(t, b, &d, user, "farewell")
	if caller.calls != 1 || caller.destination != "70000000000" || !strings.Contains(result.Text, m.result.Summary) {
		t.Fatal("wrong resolved destination or answer")
	}
	if rows, err := b.Store.Bookings.ListActive(t.Context(), user.UserID, time.Now()); err != nil || len(rows) != 0 {
		t.Fatal("an inquiry should not create a booking")
	}
}
