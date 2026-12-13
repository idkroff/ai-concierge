package bot

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/usecase"
)

func pageBooking(t *testing.T, c *conversation, i int, id, name string, at time.Time) entity.Booking {
	t.Helper()
	now := time.Now()
	b := entity.Booking{UserID: c.uid, ID: id, UserName: "Тест", Status: "confirmed", CreatedAt: now, UpdatedAt: now, StartedAt: now,
		BookingDraft: entity.BookingDraft{Restaurant: name, Phone: "70000000000", StartsAt: at.Add(time.Duration(i) * time.Minute), Guests: 2}}
	change := entity.BookingChange{UserID: b.UserID, BookingID: b.ID, ID: fmt.Sprint("created-", i), Action: "created", CreatedAt: now}
	if err := c.h.store.Bookings.Create(t.Context(), &b, &change); err != nil {
		t.Fatal(err)
	}
	return b
}

func checkPageText(t *testing.T, s string) {
	t.Helper()
	n := len(utf16.Encode([]rune(s)))
	if !utf8.ValidString(s) || n == 0 || n > 4096 {
		t.Fatalf("invalid Telegram text of length %d", n)
	}
}

func TestBookingsHundredPages(t *testing.T) {
	c := chatTest(t)
	c.signup()
	start := time.Now().Add(time.Hour)
	for i := 100; i > 0; i-- {
		pageBooking(t, c, i, fmt.Sprintf("id-%03d", i), fmt.Sprintf("Место %03d\n%s", i, strings.Repeat("🍕", 255)), start)
	}
	c.h.session(c.uid).Task = &usecase.Task{ID: "untouched", UserID: c.uid}
	current := c.message("/bookings", "Ваши брони · 1/10")
	first := current
	snapshot := ""
	for p := 0; p < 10; p++ {
		expected := c.h.bookingsPage(t.Context(), c.uid, p, snapshot)
		if current.text != expected.Text || len(expected.Rows) != 11 || strings.Count(expected.Text, "\n") != 10 {
			t.Fatalf("invalid page %d", p+1)
		}
		checkPageText(t, current.text)
		for i, row := range expected.Rows[:10] {
			position := p*10 + i + 1
			if len(row) != 1 || row[0].Key != "bk" || row[0].Data != fmt.Sprintf("id-%03d", position) || row[0].Label != fmt.Sprintf("Подробнее · %d", position) {
				t.Fatalf("misdirected details at %d", position)
			}
			line := fmt.Sprintf("\n%d. Место %03d ", position, position)
			when := start.Add(time.Duration(position) * time.Minute).In(usecase.Moscow).Format("02.01.2006 15:04")
			if !strings.Contains(current.text, line) || !strings.Contains(current.text, when) {
				t.Fatalf("truncated or misplaced row %d", position)
			}
		}
		for _, row := range expected.Rows {
			for _, button := range row {
				if len("\f"+button.Key+"|"+button.Data) > 64 {
					t.Fatal("oversized Telegram callback")
				}
			}
		}
		nav := expected.Rows[10]
		if p == 0 || p == 9 {
			if len(nav) != 1 {
				t.Fatal("unexpected end-page buttons")
			}
		} else if len(nav) != 2 {
			t.Fatal("missing previous/next buttons")
		}
		if p < 9 {
			_, snapshot, _ = strings.Cut(nav[len(nav)-1].Data, "|")
			current = c.click(current.data["bp"], fmt.Sprintf("Ваши брони · %d/10", p+2))
		}
	}
	c.click(current.data["bk"], "Место 100")
	c.click(current.data["bp"], "Ваши брони · 9/10")
	c.click(first.data["bk"], "Место 010")
	if c.h.session(c.uid).Task.ID != "untouched" || c.caller.calls.Load() != 0 {
		t.Fatal("navigation changed active task")
	}
}

func TestBookingPageIsolationAndStaleCallbacks(t *testing.T) {
	c := chatTest(t)
	c.signup()
	at := time.Now().Add(time.Hour)
	var last entity.Booking
	for i := 1; i <= 11; i++ {
		last = pageBooking(t, c, i, fmt.Sprint("item-", i), "Альфа", at)
	}
	first := c.message("/bookings", "1/2")
	second := c.click(first.data["bp"], "2/2")
	if !strings.Contains(second.text, "11. Альфа") || strings.Contains(second.text, "12. Альфа") {
		t.Fatal("wrong last page")
	}
	owner := c.uid
	c.uid++
	c.signup()
	for i := 1; i <= 11; i++ {
		pageBooking(t, c, i, fmt.Sprint("other-", i), "Бета", at)
	}
	c.click(first.data["bp"], expiredBookingsPage)
	c.click(second.data["bk"], usecase.MissingBooking)
	c.uid = owner
	for _, bad := range []string{"-1", "1|wrong", "999999999999999999999999|" + strings.Repeat("a", 24), "0|" + strings.Repeat("b", 24)} {
		c.click("\fbp|"+bad, expiredBookingsPage)
	}
	before := last.BookingDraft
	last.Status = "cancelled"
	if err := c.h.store.Bookings.Update(t.Context(), &last, &entity.BookingChange{UserID: owner, BookingID: last.ID, ID: "cancel", Action: "cancel", OldParams: before}); err != nil {
		t.Fatal(err)
	}
	c.click(first.data["bp"], expiredBookingsPage)
	c.click(second.data["bk"], usecase.MissingBooking)
	c.click("\fic|"+last.ID, usecase.MissingBooking)
	r := c.message("/bookings", "Ваши брони")
	if r.data["bp"] != "" || strings.Contains(r.text, "11. Альфа") {
		t.Fatal("stale navigation shown")
	}
	if err := c.h.store.Eraser.EraseUser(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	c.click(first.data["bk"], usecase.MissingBooking)
	c.click(first.data["bp"], "Активных броней нет")
}

func TestBookingsLongHistory(t *testing.T) {
	c := chatTest(t)
	c.signup()
	id := strings.Repeat("Ж", 80)
	b := pageBooking(t, c, 1, id, "Кафе", time.Now().Add(time.Hour))
	ctx := t.Context()
	for i := range 60 {
		h := entity.BookingChange{UserID: b.UserID, BookingID: id, ID: fmt.Sprintf("h%02d", i), Action: "cancel", Outcome: "refused", OutcomeReason: strings.Repeat("🍵", 80), CreatedAt: time.Now()}
		if err := c.h.store.Bookings.AppendHistory(ctx, c.uid, &h); err != nil {
			t.Fatal(err)
		}
	}
	msg := c.message("/bookings", "Ваши брони\n1. Кафе")
	if len(msg.data["bk"]) > 64 || msg.data["bp"] != "" {
		t.Fatal("invalid one-booking buttons")
	}
	_, before := c.api.last(c.uid)
	c.press(t, c.uid, msg.data["bk"])
	c.api.mu.Lock()
	replies := slices.Clone(c.api.replies[c.uid][before:])
	c.api.mu.Unlock()
	if len(replies) < 2 {
		t.Fatal("expected long history split")
	}
	var joined strings.Builder
	for i, reply := range replies {
		checkPageText(t, reply.text)
		joined.WriteString(reply.text)
		if i < len(replies)-1 && len(reply.data) > 0 {
			t.Fatal("calendar before the final part")
		}
	}
	changes, err := c.h.store.Bookings.History(ctx, c.uid, id)
	if err != nil {
		t.Fatal(err)
	}
	if joined.String() != usecase.Card(b, changes) {
		t.Fatal("dropped or duplicated history text")
	}
	calendar := replies[len(replies)-1].data["ic"]
	if calendar == "" || len(calendar) > 64 {
		t.Fatal("invalid calendar callback")
	}
}
