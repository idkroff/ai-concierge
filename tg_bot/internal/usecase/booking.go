package usecase

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
)

const (
	Unavailable    = "Память временно недоступна, попробуйте позже"
	MissingBooking = "Не нашёл активной брони по вашему описанию. Ваши брони: /bookings. Если нужно забронировать заново, напишите, куда, когда и на сколько человек"
	MissingFact    = "Такого факта нет"
	Closed         = "Это поручение уже закрыто"
	LimitText      = "Достигнут дневной лимит звонков (3). Попробуйте завтра"
	DailyLimit     = 3
)

type Button struct{ Label, Key, Data string }
type Reply struct {
	Text         string
	Rows         [][]Button
	Confirmation bool
}

func Text(s string) Reply          { return Reply{Text: s} }
func (r *Reply) Row(btn ...Button) { r.Rows = append(r.Rows, btn) }
func id() string                   { return ulid.Make().String() }

// A user has at most one editable task. On confirmation it is consumed
// before any external side effect, and a separate snapshot follows the call.
type Task struct {
	ID         string
	UserID     int64
	Type       entity.TaskType
	StartedAt  time.Time
	Messages   int
	Booking    entity.Booking
	Before     entity.BookingDraft
	Candidates []string
	Intent     Intent
	Slot       string
	Suggested  string
	Ready      bool
	Applied    []entity.Preference
	Excluded   []string
	Detail     string
}

type Dialog struct {
	Task                *Task
	EditID, ForgetNonce string
	ForgetCount         int
}

type BookingUsecase struct {
	Store   *repo.Store
	Model   Model
	Caller  CallerClient
	Events  EventLogger
	Enabled bool
}

func (u *BookingUsecase) Log(uid int64, t *Task, kind string, attrs map[string]any, at time.Time) {
	if u.Events == nil {
		return
	}
	ev := entity.Event{UserID: uid, TS: at, Type: kind, Attrs: attrs}
	if t != nil {
		ev.TaskID = t.ID
		ev.TaskType = t.Type
		ev.BookingID = t.Booking.ID
		ev.StartedAt = t.StartedAt
	}
	u.Events.Log(ev)
}

func (u *BookingUsecase) modelEvent(t *Task, purpose string, start time.Time) {
	u.Log(t.UserID, t, "llm_call", map[string]any{"purpose": purpose, "kind": "completion", "attempts": 1, "ms": time.Since(start).Milliseconds()}, time.Now())
}

var (
	changes      = regexp.MustCompile(`(?i)(перенес|перенос|перенести|перенеси|отмен|сдвин|снова|опять|как (и )?в прошл|как обычно|позже|раньше|измен[иья].*брон)`)
	bookingWords = regexp.MustCompile(`(?i)(заброни|зака(жи|зать).*стол|бронь|резервир|брониру)`)
	directCall   = regexp.MustCompile(`(?i)(звон|узна[йть]|уточн|спрос[иь]|запиш|закаж|договорись|свяжись|выясни|сообщи|предупреди|\+?\d[ \d()\-]{8,}\d)`)
)

func StandaloneRequest(text string) bool {
	return !strings.HasPrefix(text, "/") && !changes.MatchString(text) && (directCall.MatchString(text) || bookingWords.MatchString(text))
}

func (u *BookingUsecase) HandleMessage(ctx context.Context, d *Dialog, user entity.User, in MemoryInput) Reply {
	uid := user.UserID
	content := map[string]any{"len": utf8.RuneCountInString(in.Text)}
	if t := d.Task; t != nil && t.Slot != "" && !changes.MatchString(in.Text) && !bookingWords.MatchString(in.Text) && !directCall.MatchString(in.Text) {
		t.Messages++
		u.Log(uid, t, "message_received", content, in.At)
		return u.answer(ctx, d, t, in.Text)
	}
	d.Task = nil
	t := &Task{ID: id(), StartedAt: in.At, UserID: uid, Type: entity.Other, Messages: 1}
	t.Booking = entity.Booking{UserID: uid, UserName: user.Name, StartedAt: in.At}
	number, withoutNumber, ambiguous := explicitDestination(in.Text)
	if ambiguous {
		u.Log(uid, t, "message_received", content, in.At)
		return Text("Укажите один российский номер телефона целиком и повторите поручение.")
	}
	if u.Enabled {
		intent, simple := ParseSimple(in.Text, in.At)
		if !simple {
			start := time.Now()
			parsed, err := u.Model.Parse(ctx, in.Text, in.At.In(Moscow))
			if err == nil {
				intent = parsed
			}
			if intent != nil {
				t.Type = intent.Type
			}
			u.modelEvent(t, "parse", start)
		}
		if intent != nil {
			t.Type = intent.Type
			t.Intent = *intent
			t.Intent.RestaurantName = restaurantName(intent.RestaurantName)
			t.Intent.RequestNote = requestNote(intent.RequestNote)
			if t.Type == "" {
				t.Type = entity.Other
			}
			if intent.RepeatMarker && t.Type == entity.NewBooking {
				t.Type = entity.Repeat
			}
		} else if !StandaloneRequest(in.Text) {
			u.Log(uid, t, "message_received", content, in.At)
			return Text(Unavailable)
		}
	}
	if t.Type == entity.NewBooking || t.Type == entity.Repeat {
		t.Booking.ID = id()
	}
	// Resolve the target before emitting task metadata. Retain the original
	// input timestamp so matching latency remains part of M-1.
	defer func() {
		u.Log(uid, t, "message_received", content, in.At)
		if t.Type != entity.Other {
			u.Log(uid, t, "task_started", nil, in.At.Add(time.Microsecond))
		}
	}()
	switch t.Type {
	case entity.Reschedule, entity.Cancel:
		list, err := u.Store.Bookings.ListForMatching(ctx, uid)
		if err != nil {
			return Text(Unavailable)
		}
		result := (Matcher{Moscow}).Match(t.Intent.Features(), list, in.At)
		switch result.Kind {
		case None:
			return Text(MissingBooking)
		case Past:
			b := result.Bookings[0]
			return Text(fmt.Sprintf("Бронь в „%s“ на %s уже прошла. Переносить и отменять можно только будущие брони", b.Restaurant, b.StartsAt.In(Moscow).Format("02.01.2006")))
		case Several:
			r := Text("Какую бронь?")
			for _, b := range result.Bookings {
				t.Candidates = append(t.Candidates, b.ID)
				r.Row(Button{fmt.Sprintf("%s, %s", b.Restaurant, stamp(b.StartsAt)), "bs", t.ID + "|" + b.ID})
			}
			d.Task = t
			return r
		case One:
			return u.change(ctx, d, t, result.Bookings[0])
		}
	case entity.Repeat:
		name := strings.TrimSpace(t.Intent.RestaurantName)
		if name == "" {
			return Text("В каком ресторане повторить бронь? Напишите «как в прошлый раз в …» и название ресторана.")
		}
		last, err := u.Store.Bookings.LastInRestaurant(ctx, uid, NormKey(name))
		if errors.Is(err, repo.ErrBookingNotFound) {
			return Text(fmt.Sprintf("Не нашёл прошлых броней в „%s“. Напишите, когда и на сколько человек бронировать", name))
		}
		if err != nil || last == nil {
			return Text(Unavailable)
		}
		b := &t.Booking
		b.Restaurant = last.Restaurant
		b.RestaurantNorm = last.RestaurantNorm
		b.Phone = last.Phone
		b.Address = last.Address
		b.VenueType = last.VenueType
		b.Guests = last.Guests
		if t.Intent.Guests > 0 {
			b.Guests = t.Intent.Guests
		}
		return u.slots(ctx, d, t)
	case entity.NewBooking, entity.Other:
		if number == "" && u.Enabled && t.Type == entity.Other && !directCall.MatchString(in.Text) && !bookingWords.MatchString(in.Text) && t.Intent.RestaurantName == "" {
			return Text("Принял")
		}
		var parsed *entity.ParsedCall
		var err error
		if number != "" {
			if withoutNumber == "" {
				return Text("Укажите, о чём договориться по телефону.")
			}
			// Never accept a generated replacement number. Authorization, quota and the
			// caller's destination allowlist still run on the confirmed start_call.
			parsed = &entity.ParsedCall{PhoneNumber: number, Context: withoutNumber, IsHotline: strings.HasPrefix(number, "7800")}
		} else {
			parsed, err = u.Caller.Parse(ctx, in.Text)
		}
		if err != nil || parsed == nil || parsed.PhoneNumber == "" {
			return Text("Не получилось определить номер телефона. Укажите номер явно или уточните название организации.")
		}
		b := &t.Booking
		b.Restaurant = first(t.Intent.RestaurantName, parsed.Organization, parsed.DisplayName)
		b.Phone = parsed.PhoneNumber
		b.Address = parsed.Address
		b.VenueType = t.Intent.VenueType
		if b.VenueType == "" {
			b.VenueType = venue(in.Text + " " + parsed.DisplayName + " " + parsed.Organization)
		}
		t.Detail = parsed.DisplayName
		if parsed.IsHotline {
			t.Detail += " ⚠️ федеральная линия"
		}
		if t.Type == entity.Other {
			b.Context = parsed.Context
			return u.confirmation(ctx, d, t)
		}
		b.RestaurantNorm = NormKey(b.Restaurant)
		b.Guests = t.Intent.Guests
		return u.slots(ctx, d, t)
	}
	return Text(Unavailable)
}

func first(parts ...string) string {
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			return strings.TrimSpace(p)
		}
	}
	return ""
}

func venue(text string) string {
	text = strings.ToLower(text)
	for _, v := range []struct{ name, kind string }{{"кафе", "cafe"}, {"ресторан", "restaurant"}, {"бар ", "bar"}} {
		if strings.Contains(text, v.name) {
			return v.kind
		}
	}
	return "unknown"
}

func stamp(t time.Time) string { return t.In(Moscow).Format("02.01.2006 15:04") }
func (u *BookingUsecase) SelectCandidate(ctx context.Context, d *Dialog, t *Task, bid string) Reply {
	if t == nil || !slices.Contains(t.Candidates, bid) {
		return Text(MissingBooking)
	}
	b, err := u.Store.Bookings.Get(ctx, t.UserID, bid)
	if errors.Is(err, repo.ErrBookingNotFound) {
		return Text(MissingBooking)
	}
	if err != nil {
		return Text(Unavailable)
	}
	if b.Status != "confirmed" || !b.StartsAt.After(time.Now()) {
		return Text(MissingBooking)
	}
	t.Candidates = nil
	return u.change(ctx, d, t, *b)
}

func (u *BookingUsecase) change(ctx context.Context, d *Dialog, t *Task, b entity.Booking) Reply {
	t.Booking = b
	t.Booking.StartedAt = t.StartedAt
	t.Before = b.BookingDraft
	t.Booking.Context = ""
	if t.Type == entity.Cancel {
		return u.confirmation(ctx, d, t)
	}
	x := t.Intent
	if x.ShiftMinutes != 0 && x.NewDate == "" && x.NewTime == "" {
		if x.ShiftMinutes > 525600 || x.ShiftMinutes < -525600 {
			return Text("Уточните новую дату и время.")
		}
		t.Booking.StartsAt = b.StartsAt.Add(time.Duration(x.ShiftMinutes) * time.Minute)
	} else {
		if x.NewTime == "" && x.NewDate == "" {
			t.Slot = "change"
			d.Task = t
			return Text("На какую дату или время перенести бронь?")
		}
		date := b.StartsAt.In(Moscow)
		if x.NewDate != "" {
			var ok bool
			date, ok = ResolveDate(x.NewDate, t.StartedAt.In(Moscow))
			if !ok {
				return Text("Уточните новую дату.")
			}
		}
		at, err := atTime(date, first(x.NewTime, b.StartsAt.In(Moscow).Format("15:04")))
		if err != nil {
			return Text("Уточните новое время.")
		}
		t.Booking.StartsAt = at
	}
	if t.Booking.StartsAt.Equal(b.StartsAt) {
		return Text("Бронь уже на это время.")
	}
	return u.confirmation(ctx, d, t)
}

func atTime(date time.Time, clock string) (time.Time, error) {
	return time.ParseInLocation("2006-01-02 15:04", date.In(Moscow).Format(time.DateOnly)+" "+clock, Moscow)
}

func (u *BookingUsecase) slots(ctx context.Context, d *Dialog, t *Task) Reply {
	b := &t.Booking
	d.Task = t
	if b.Restaurant == "" {
		t.Slot = "restaurant"
		return Text("Как называется ресторан?")
	}
	if b.UserName == "" {
		t.Slot = "name"
		return Text("На какое имя оформить бронь? Задайте его командой /name Иван.")
	}
	date, ok := ResolveDate(first(t.Intent.NewDate, t.Intent.SearchDate), t.StartedAt.In(Moscow))
	if !ok {
		t.Slot = "date"
		return Text("На какую дату?")
	}
	at, err := atTime(date, first(t.Intent.NewTime, t.Intent.SearchTime))
	if err != nil {
		t.Slot = "time"
		r := Text("На какое время?")
		if t.Type == entity.Repeat {
			prefs, err := u.Store.Preferences.ListActiveByCategory(ctx, t.UserID, entity.Time)
			if err != nil {
				d.Task = nil
				return Text(Unavailable)
			}
			if len(prefs) > 0 && ValidValue(entity.Time, prefs[0].Value) {
				t.Suggested = prefs[0].Value
				r.Row(Button{t.Suggested, "ts", t.ID + "|" + strings.ReplaceAll(t.Suggested, ":", "")})
			}
		}
		return r
	}
	b.StartsAt = at
	if b.Guests == 0 || b.Guests > 100 {
		t.Slot = "guests"
		return Text("На сколько человек?")
	}
	t.Slot = ""
	prefs, err := u.Store.Preferences.ListActiveByCategory(ctx, t.UserID, entity.Hall, entity.Table, entity.Menu)
	if err != nil && t.Type == entity.Repeat {
		d.Task = nil
		return Text(Unavailable)
	}
	if err == nil {
		t.Applied = prefs
	}
	return u.confirmation(ctx, d, t)
}

func (u *BookingUsecase) SetName(ctx context.Context, d *Dialog, name string) Reply {
	if d.Task == nil || d.Task.Slot != "name" {
		return Text("Имя сохранено")
	}
	d.Task.Booking.UserName = name
	return u.slots(ctx, d, d.Task)
}

var numericDate = regexp.MustCompile(`^\d{2}\.\d{2}$`)

func requestNote(text string) string {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) > 160 || strings.ContainsAny(text, "\n\r\x00") || Sensitive(text) || thirdPerson.MatchString(text) {
		return ""
	}
	return text
}

// Consume the complete reply or delegate it. A recognized HH:MM alone must
// never silently discard the new day in e.g. "на следующую субботу в 21:00".
func dateTimeAnswer(text string) (date, clock string, ok bool) {
	for _, word := range strings.Fields(strings.ToLower(text)) {
		word = strings.Trim(word, ".,!?")
		if word == "в" || word == "на" || word == "к" {
			continue
		}
		ref := relativeDays[word]
		if numericDate.MatchString(word) {
			ref = "d:" + word
		}
		if ref != "" && date == "" {
			date = ref
			continue
		}
		if at, err := time.Parse("15:04", word); err == nil && clock == "" {
			clock = at.Format("15:04")
			continue
		}
		return "", "", false
	}
	return date, clock, date != "" || clock != ""
}

func (u *BookingUsecase) answer(ctx context.Context, d *Dialog, t *Task, answer string) Reply {
	switch t.Slot {
	case "restaurant":
		if utf8.RuneCountInString(answer) > 100 || Sensitive(answer) {
			return Text("Уточните название ресторана.")
		}
		t.Booking.Restaurant = answer
		t.Booking.RestaurantNorm = NormKey(answer)
	case "name":
		return Text("Сохраните имя командой /name Иван.")
	case "guests":
		parts := strings.Fields(strings.ToLower(answer))
		if len(parts) == 0 {
			return Text("На сколько человек?")
		}
		counts := map[string]string{"один": "1", "одного": "1", "двое": "2", "двоих": "2", "два": "2", "трое": "3", "троих": "3", "три": "3", "четверых": "4", "четыре": "4"}
		raw := parts[0]
		if raw == "на" && len(parts) > 1 {
			raw = parts[1]
		}
		n, err := strconv.ParseUint(first(counts[raw], raw), 10, 32)
		if err != nil || n == 0 || n > 100 {
			return Text("Сколько гостей? Укажите число от 1 до 100.")
		}
		t.Booking.Guests = uint32(n)
	default:
		date, clock, ok := dateTimeAnswer(answer)
		if !ok {
			start := time.Now()
			intent, err := u.Model.Parse(ctx, answer, time.Now().In(Moscow))
			u.modelEvent(t, "parse", start)
			if err != nil || intent == nil {
				d.Task = nil
				return Text(Unavailable)
			}
			date = first(intent.NewDate, intent.SearchDate)
			clock = first(intent.NewTime, intent.SearchTime)
			if t.Slot == "change" {
				t.Intent.ShiftMinutes = intent.ShiftMinutes
			}
			if note := requestNote(intent.RequestNote); note != "" {
				t.Intent.RequestNote = note
			}
		}
		if date != "" {
			t.Intent.NewDate = date
		}
		if clock != "" {
			t.Intent.NewTime = clock
		}
		if t.Slot == "change" && date == "" && clock == "" && t.Intent.ShiftMinutes == 0 {
			return Text("Уточните новую дату или время, например «на субботу в 21:00».")
		}
		if t.Slot == "change" {
			t.Slot = ""
			return u.change(ctx, d, t, t.Booking)
		}
	}
	return u.slots(ctx, d, t)
}

func (u *BookingUsecase) SuggestedTime(ctx context.Context, d *Dialog, t *Task, data string) Reply {
	if t.Slot != "time" || t.Suggested == "" || strings.ReplaceAll(t.Suggested, ":", "") != data {
		return Text(Closed)
	}
	return u.answer(ctx, d, t, t.Suggested)
}
