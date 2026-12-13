package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/memorytest"
)

type fakeModel struct {
	intent Intent
	result Outcome
	err    error
	facts  []ExtractedFact
}

func (m *fakeModel) Parse(context.Context, string, time.Time) (*Intent, error) {
	return &m.intent, m.err
}

func (m *fakeModel) Judge(context.Context, entity.TaskType, []TranscriptEntry) (Outcome, error) {
	return m.result, m.err
}

func (m *fakeModel) Extract(context.Context, []UserMessage, []entity.Preference) ([]ExtractedFact, error) {
	return m.facts, m.err
}

func (m *fakeModel) Embed(_ context.Context, s string) ([]float32, error) {
	if s == "тихий зал" {
		return []float32{1, 0}, m.err
	}
	return []float32{0, 1}, m.err
}

type fakeCaller struct {
	calls, parses    int
	payload, request string
	err              error
}

func (f *fakeCaller) Parse(_ context.Context, s string) (*entity.ParsedCall, error) {
	f.parses++
	return &entity.ParsedCall{PhoneNumber: "70000000000", Organization: "Пушкин", Context: s}, nil
}

func (f *fakeCaller) StartCall(_ context.Context, key, phone, payload string, _ bool) (string, <-chan entity.CallEvent, func(string, string) error, error) {
	f.request = key
	f.calls++
	f.payload = payload
	events := make(chan entity.CallEvent, 3)
	events <- entity.CallEvent{Type: "yandex.input_transcript", Payload: []byte(`{"text":"Бронь подтверждаю"}`)}
	events <- entity.CallEvent{Type: "call.ended", Payload: []byte(`{"reason":"farewell"}`)}
	close(events)
	return id(), events, nil, f.err
}

func fixture() (*BookingUsecase, *fakeModel, *fakeCaller, entity.User) {
	m := &fakeModel{intent: Intent{Type: entity.NewBooking, RestaurantName: "Пушкин", Guests: 2, NewDate: "tomorrow", NewTime: "19:00"}, result: Outcome{Agreed: true, StaffSpoke: true}}
	c := &fakeCaller{}
	return &BookingUsecase{Enabled: true, Store: memorytest.New(), Model: m, Caller: c}, m, c, entity.User{UserID: 1, Name: "Иван"}
}

func input(text string) MemoryInput {
	return MemoryInput{Key: id(), UserID: 1, At: time.Now(), UserMessage: UserMessage{MessageID: 23, Text: text}}
}

func send(t *testing.T, b *BookingUsecase, d *Dialog, user entity.User, text string) Reply {
	t.Helper()
	r := b.HandleMessage(t.Context(), d, user, input(text))
	if !r.Confirmation || d.Task == nil {
		t.Fatalf("expected confirmation for %q, got %+v", text, r)
	}
	return r
}

func complete(t *testing.T, b *BookingUsecase, d *Dialog, user entity.User, reason string) Reply {
	t.Helper()
	live, r := b.Confirm(t.Context(), d, user, d.Task.ID)
	if live == nil || d.Task != nil {
		t.Fatalf("call: %v", r)
	}
	for upd := range live.Updates {
		if upd.Ended {
			if len(upd.Transcript) != 1 || upd.Transcript[0].Role != RoleCallee {
				t.Fatal("missing transcript")
			}
			upd.EndReason = reason
			if reason == "cancelled" {
				upd.Transcript = nil
			}
			return b.OnCallEnded(t.Context(), live, upd)
		}
	}
	t.Fatal("no terminal update")
	return Reply{}
}

func TestTC01NewBookingOutcomes(t *testing.T) {
	for _, test := range []struct {
		reason string
		out    Outcome
		want   string
	}{
		{"farewell", Outcome{StaffSpoke: true, Agreed: true}, "confirmed"},
		{"abonent_hangup", Outcome{StaffSpoke: true, Refused: true, Reason: "нет мест"}, "rejected"},
		{"timeout", Outcome{StaffSpoke: true, Agreed: true}, "no_answer"},
		{"cancelled", Outcome{}, ""},
	} {
		t.Run(test.reason, func(t *testing.T) {
			for range 5 {
				b, m, _, user := fixture()
				m.result = test.out
				var d Dialog
				send(t, b, &d, user, "Забронируй столик")
				key := d.Task.Booking.ID
				complete(t, b, &d, user, test.reason)
				row, err := b.Store.Bookings.Get(t.Context(), 1, key)
				if test.want == "" {
					if !errors.Is(err, repo.ErrBookingNotFound) {
						t.Fatalf("cancelled: %+v", row)
					}
					continue
				}
				if err != nil || row.Status != test.want || row.Phone == "" || row.Restaurant == "" || row.Guests != 2 || row.UserName != "Иван" || row.LastCallID == "" || row.StartsAt.IsZero() {
					t.Fatalf("%+v %v", row, err)
				}
				if len(memorytest.Transcripts(b.Store, 1)) != 1 {
					t.Fatal("missing transcript")
				}
			}
		})
	}
}

func TestSpokenPartySizeAndConfirmation(t *testing.T) {
	for n, want := range map[uint32]string{
		1: "на одного человека", 2: "на двоих", 3: "на троих", 4: "на четверых",
		10: "на десятерых", 11: "для группы из 11 человек", 21: "для группы из 21 человека", 111: "для группы из 111 человек",
	} {
		task := Task{Type: entity.NewBooking}
		task.Booking.Restaurant = "Сосны"
		task.Booking.Guests = n
		task.Booking.StartsAt = time.Date(2026, 12, 15, 19, 30, 0, 0, Moscow)
		req := task.callContext()
		if !strings.Contains(req, "столик "+want+".") || !strings.Contains(req, "Сосны") || !strings.Contains(req, "15.12.2026 19:30") {
			t.Errorf("spoken request for %d guests: %q", n, req)
		}
	}
	if guestText(2) != "2 гостя" {
		t.Fatal("phone wording leaked into the user's confirmation")
	}
}

func TestRescheduleSpeechKeepsBothTimes(t *testing.T) {
	task := Task{Type: entity.Reschedule}
	task.Before.StartsAt = time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	task.Booking.StartsAt = task.Before.StartsAt.Add(time.Hour)
	if !strings.Contains(task.callContext(), "с 19:00 на 20:00") {
		t.Fatal(task.callContext())
	}
	task.Booking.StartsAt = task.Before.StartsAt.Add(24 * time.Hour)
	req := task.callContext()
	if !strings.Contains(req, "обе даты") || strings.Contains(req, "с 19:00 на 19:00") {
		t.Fatal(req)
	}
}

func TestVoiceFailureDoesNotInventRestaurantOutcome(t *testing.T) {
	for _, tc := range []struct{ reason, notice string }{
		{"role_guard", "Защита остановила"},
		{"voice_error", "сбой голосового сервиса"},
		{"conversation_timeout", "Время разговора истекло"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			b, m, _, user := fixture()
			var d Dialog
			send(t, b, &d, user, "Забронируй стол на завтра")
			m.result = Outcome{StaffSpoke: true, Refused: true, Reason: "нет столиков"}
			reply := complete(t, b, &d, user, tc.reason)
			if !strings.Contains(reply.Text, "Ресторан отказал (нет столиков)") || !strings.Contains(reply.Text, tc.notice) {
				t.Fatal(reply.Text)
			}
			result, _ := b.judge(t.Context(), &Task{}, CallUpdate{EndReason: tc.reason, Ended: true})
			if result != "interrupted" {
				t.Fatal("no restaurant decision", result)
			}
		})
	}
}

func TestTC02TC04TC08TC09TC15History(t *testing.T) {
	b, m, c, user := fixture()
	ctx := t.Context()
	var d Dialog
	send(t, b, &d, user, "Забронируй столик")
	key := d.Task.Booking.ID
	complete(t, b, &d, user, "farewell")
	m.intent = Intent{Type: entity.Reschedule, ShiftMinutes: 60, SearchDate: "tomorrow"}
	for n := 19; n < 21; n++ {
		r := send(t, b, &d, user, "Перенеси на час позже")
		if !strings.Contains(r.Text, fmt.Sprintf("%d:00 → %d:00", n, n+1)) || c.calls != n-18 {
			t.Fatalf("%+v", r)
		}
		complete(t, b, &d, user, "farewell")
	}
	history, err := b.Store.Bookings.History(ctx, 1, key)
	row, _ := b.Store.Bookings.Get(ctx, 1, key)
	if err != nil || len(history) != 3 || history[0].OldParams.StartsAt.In(Moscow).Hour() != 20 || history[1].NewParams.StartsAt.In(Moscow).Hour() != 20 || row.StartsAt.In(Moscow).Hour() != 21 {
		t.Fatalf("history: %+v", history)
	}
	if !strings.Contains(Card(*row, history), "20:00 → 21:00") {
		t.Fatal("missing latest change")
	}
	m.intent = Intent{Type: entity.Cancel}
	if b.HandleMessage(ctx, &d, user, input("Отмени бронь")).Text != LimitText || c.calls != 3 {
		t.Fatal("TC-29 limit")
	}
	if err = b.Store.Calls.Reset(ctx, 1); err != nil {
		t.Fatal(err)
	}
	send(t, b, &d, user, "Отмени бронь")
	if r := complete(t, b, &d, user, "farewell"); r.Text != "Бронь отменена" {
		t.Fatal(r)
	}
	active, err := b.Store.Bookings.ListActive(ctx, 1, time.Now())
	if err != nil || len(active) != 0 {
		t.Fatal(active)
	}
	if c.parses != 1 {
		t.Fatalf("unexpected /parse %d", c.parses)
	}
}

func TestTC05TC06TC07Repeat(t *testing.T) {
	b, m, c, user := fixture()
	ctx := t.Context()
	var d Dialog
	send(t, b, &d, user, "Забронируй")
	complete(t, b, &d, user, "farewell")
	m.intent = Intent{Type: entity.Repeat, RestaurantName: "Пушкин", SearchDate: "tomorrow", SearchTime: "20:00"}
	r := send(t, b, &d, user, "Как в прошлый раз")
	if !strings.Contains(r.Text, "70000000000") || !strings.Contains(r.Text, "2 гостя") || c.parses != 1 {
		t.Fatalf("%v", r)
	}
	complete(t, b, &d, user, "farewell")
	m.intent.SearchDate = ""
	m.intent.SearchTime = ""
	if r = b.HandleMessage(ctx, &d, user, input("Как в прошлый раз")); r.Text != "На какую дату?" {
		t.Fatal(r)
	}
	addPref(t, b.Store, "19:00", entity.Time)
	if r = b.HandleMessage(ctx, &d, user, input("завтра")); r.Text != "На какое время?" || len(r.Rows) != 1 || r.Rows[0][0].Label != "19:00" {
		t.Fatal(r)
	}
	r = b.SuggestedTime(ctx, &d, d.Task, "1900")
	if !r.Confirmation || !strings.Contains(r.Text, "19:00") {
		t.Fatal(r)
	}
	m.intent.RestaurantName = "Кафе Z"
	if r = b.HandleMessage(ctx, &d, user, input("опять в Кафе Z")); !strings.Contains(r.Text, "Не нашёл прошлых броней") || c.calls != 2 {
		t.Fatal(r)
	}
}

func TestTC10TC16StaleTaskAndForeignConfirm(t *testing.T) {
	b, _, c, user := fixture()
	var d Dialog
	send(t, b, &d, user, "Поручение 1")
	key := d.Task.ID
	send(t, b, &d, user, "Поручение 2")
	for _, bad := range []string{"", key, "bad"} {
		if live, _ := b.Confirm(t.Context(), &d, user, bad); live != nil || d.Task == nil {
			t.Fatal("stale confirmation")
		}
	}
	if live, _ := b.Confirm(t.Context(), &d, entity.User{UserID: 2}, d.Task.ID); live != nil {
		t.Fatal("foreign confirmation")
	}
	d.Task = nil
	if live, _ := b.Confirm(t.Context(), &d, user, key); live != nil || c.calls > 0 {
		t.Fatal("confirmation after cancellation")
	}
}

func TestTC11TC12TC13TC14Matching(t *testing.T) {
	b, m, c, user := fixture()
	var d Dialog
	for range 2 {
		send(t, b, &d, user, "Забронируй")
		complete(t, b, &d, user, "farewell")
	}
	m.intent = Intent{Type: entity.Reschedule, SearchDate: "tomorrow", NewTime: "21:00"}
	r := b.HandleMessage(t.Context(), &d, user, input("перенеси завтрашнюю бронь на 21:00"))
	if len(r.Rows) != 2 || r.Text != "Какую бронь?" {
		t.Fatal(r)
	}
	second := d.Task.Candidates[1]
	if b.SelectCandidate(t.Context(), &d, d.Task, "bad").Text != MissingBooking {
		t.Fatal("accepted foreign candidate")
	}
	if r = b.SelectCandidate(t.Context(), &d, d.Task, second); !r.Confirmation || d.Task.Booking.ID != second || c.calls != 2 {
		t.Fatal(r)
	}
	m.intent.RestaurantName = "Другое"
	if b.HandleMessage(t.Context(), &d, user, input("перенеси")).Text != MissingBooking {
		t.Fatal("unknown")
	}
	past := entity.Booking{UserID: 1, ID: id(), Status: "confirmed", BookingDraft: entity.BookingDraft{Restaurant: "Вчера", StartsAt: time.Now().AddDate(0, 0, -1)}}
	if err := b.Store.Bookings.Create(t.Context(), &past, &entity.BookingChange{UserID: 1, BookingID: past.ID, ID: id()}); err != nil {
		t.Fatal(err)
	}
	m.intent = Intent{Type: entity.Cancel, SearchDate: "yesterday"}
	if r = b.HandleMessage(t.Context(), &d, user, input("отмена")); !strings.Contains(r.Text, "уже прошла") || c.calls != 2 {
		t.Fatal(r)
	}
}

func TestTC17TC18TC19Failures(t *testing.T) {
	for _, kind := range []entity.TaskType{entity.Cancel, entity.Reschedule} {
		for _, test := range []struct {
			reason string
			result Outcome
			want   string
		}{
			{"timeout", Outcome{}, "ресторан не ответил"},
			{"farewell", Outcome{StaffSpoke: true, Refused: true, Reason: "нет мест"}, "ресторан отказал (нет мест)"},
			{"abonent_hangup", Outcome{Agreed: true}, "разговор прервался"},
		} {
			b, m, _, user := fixture()
			var d Dialog
			send(t, b, &d, user, "Забронируй")
			original := d.Task.Booking
			complete(t, b, &d, user, "farewell")
			m.intent = Intent{Type: kind, ShiftMinutes: 60}
			m.result = test.result
			send(t, b, &d, user, "Изменить бронь")
			if r := complete(t, b, &d, user, test.reason); !strings.Contains(r.Text, test.want) {
				t.Fatal(r)
			}
			row, _ := b.Store.Bookings.Get(t.Context(), 1, original.ID)
			history, _ := b.Store.Bookings.History(t.Context(), 1, original.ID)
			if !row.StartsAt.Equal(original.StartsAt) || row.Status != "confirmed" || len(history) != 2 {
				t.Fatal(row, history)
			}
		}
	}
}

func TestTC29ReserveReleaseAndAmbiguousStart(t *testing.T) {
	b, _, c, user := fixture()
	var d Dialog
	for _, err := range []error{errors.New("dial"), repo.ErrStartUnknown} {
		c.err = err
		send(t, b, &d, user, "Забронируй")
		if live, _ := b.Confirm(t.Context(), &d, user, d.Task.ID); live != nil {
			t.Fatal(live)
		}
	}
	if n, _ := b.Store.Calls.GetTodayCount(t.Context(), 1); n != 1 {
		t.Fatalf("quota %d", n)
	}
}

func TestTC30EventOrder(t *testing.T) {
	b, m, _, user := fixture()
	var d Dialog
	events := StartEvents(t.Context(), b.Store.Events)
	b.Events = events
	send(t, b, &d, user, "Забронируй")
	complete(t, b, &d, user, "farewell")
	m.intent = Intent{Type: entity.Reschedule, ShiftMinutes: 60}
	send(t, b, &d, user, "Перенеси")
	task := d.Task.ID
	complete(t, b, &d, user, "farewell")
	if err := events.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range memorytest.Events(b.Store) {
		if e.TaskID == task && e.Type != "llm_call" {
			if e.TaskType != entity.Reschedule || e.UserID != 1 || e.TS.IsZero() {
				t.Fatal(e)
			}
			got = append(got, e.Type)
		}
	}
	if !slices.Equal(got, []string{"message_received", "task_started", "task_confirmed", "call_started", "call_result"}) {
		t.Fatal(got)
	}
}

func TestTC32FailuresAndDisabled(t *testing.T) {
	b, m, c, user := fixture()
	var d Dialog
	m.err = errors.New("model unavailable")
	if r := b.HandleMessage(t.Context(), &d, user, input("Перенеси бронь")); r.Text != Unavailable || c.calls > 0 || c.parses > 0 {
		t.Fatal(r)
	}
	send(t, b, &d, user, "Забронируй столик")
	b.Enabled = false
	send(t, b, &d, user, "Позвони в музей")
	if c.parses != 2 {
		t.Fatal(c.parses)
	}
}

func TestTC31ConcurrentOfflineConfirmation(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var wg sync.WaitGroup
		ctx := t.Context()
		start := time.Now()
		for range 20 {
			wg.Go(func() {
				b, _, _, user := fixture()
				b.Enabled = enabled
				var d Dialog
				for range 10 {
					if r := b.HandleMessage(ctx, &d, user, input("Забронируй")); !r.Confirmation {
						t.Error(r)
					}
				}
			})
		}
		wg.Wait()
		t.Logf("fake dependencies only: 20x10, memory=%t, wall=%v", enabled, time.Since(start))
	}
}

func TestRetryRequiresAnotherConfirmationAndCanChangeTime(t *testing.T) {
	b, m, c, user := fixture()
	var d Dialog
	send(t, b, &d, user, "Забронируй стол на завтра")
	failed := d.Task
	m.result = Outcome{StaffSpoke: true, Refused: true, Reason: "нет мест"}
	r := complete(t, b, &d, user, "farewell")
	if len(r.Rows) == 0 || r.Rows[0][0].Key != "rt" {
		t.Fatal("no retry")
	}
	b.Retry(t.Context(), &d, failed)
	if d.Task.ID == failed.ID || d.Task.Ready || c.calls != 1 {
		t.Fatal("retry without clarification")
	}
	send(t, b, &d, user, "завтра в 20:00")
	if live, _ := b.Confirm(t.Context(), &d, user, failed.ID); live != nil {
		t.Fatal("old approval accepted")
	}
	m.result = Outcome{StaffSpoke: true, Agreed: true}
	complete(t, b, &d, user, "farewell")
	if c.calls != 2 || !strings.Contains(c.payload, "20:00") || c.request == failed.ID {
		t.Fatal(c.payload)
	}
}

func TestCallStreamFailureAndNoCallee(t *testing.T) {
	b, _, _, _ := fixture()
	for _, tc := range []struct {
		end  string
		want string
	}{{"no_answer", "no_answer"}, {"audiosocket_timeout", "no_answer"}, {"farewell", "interrupted"}, {"abonent_hangup", "interrupted"}} {
		got, _ := b.judge(t.Context(), &Task{}, CallUpdate{EndReason: tc.end, Transcript: []TranscriptEntry{{Role: RoleAgent, Text: "Бронь подтверждена"}}})
		if got != tc.want {
			t.Fatal(tc.end, got)
		}
	}
	lost := make(chan entity.CallEvent)
	close(lost)
	event := <-watchEvents(lost)
	if !event.Ended || event.Error == "" {
		t.Fatal("lost socket did not complete stream")
	}
}
