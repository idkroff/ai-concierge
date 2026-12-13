package usecase

import (
	"fmt"
	"testing"
	"time"

	"tg_bot/internal/domain/entity"
)

func TestTC34Matcher(t *testing.T) {
	now := time.Date(2026, 12, 31, 20, 0, 0, 0, Moscow)
	friday := now.AddDate(0, 0, 1)
	mk := func(name, kind, status string, at time.Time) entity.Booking {
		return entity.Booking{BookingDraft: entity.BookingDraft{Restaurant: name, VenueType: kind, StartsAt: at}, Status: status}
	}
	rows := []entity.Booking{
		mk("Пушкин", "restaurant", "confirmed", friday.UTC()), mk("Виктория", "cafe", "confirmed", friday.Add(time.Hour)), mk("Пушкин", "restaurant", "confirmed", now.AddDate(0, 0, -1)), mk("Сыроварня", "restaurant", "cancelled", friday),
	}
	for _, tc := range []struct {
		name, kind, date, clock string
		want                    MatchKind
	}{
		{"", "", "", "", Several},
		{"Пушкине", "", "", "", One},
		{"Пушкин", "cafe", "", "", None},
		{"Пушкин", "", "yesterday", "", Past},
		{"Пушкин", "", "d:30.12", "", Past},
		{"Пушкин", "", "d:01.01", "", One},
		{"Пушкине", "restaurant", "tomorrow", "20:00", One},
		{"", "", "wd:5", "", Several},
		{"", "", "wd:5", "21:00", One},
		{"Сыроварня", "", "tomorrow", "", None},
		{"", "", "d:31.02", "", None},
		{"", "", "today", "", None},
		{"Пушкин", "", "tomorrow", "22:00", None},
	} {
		result := (Matcher{}).Match(SearchFeatures{tc.name, tc.kind, tc.date, tc.clock}, rows, now)
		if result.Kind != tc.want {
			t.Errorf("%+v => %v", tc, result.Kind)
		}
	}
}

func TestTC37ProfileSearch(t *testing.T) {
	b, _, _, _ := fixture()
	ctx := t.Context()
	for i := range 100 {
		row := entity.Booking{ID: id(), UserID: 1, Status: "confirmed", BookingDraft: entity.BookingDraft{Restaurant: "Пушкин", StartsAt: time.Now().Add(time.Duration(i+1) * time.Hour)}}
		if err := b.Store.Bookings.Create(ctx, &row, &entity.BookingChange{ID: id(), UserID: 1, BookingID: row.ID}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 50 {
		addPref(t, b.Store, fmt.Sprintf("блюдо %d", i), entity.Menu)
	}
	var slow int
	for range 100 {
		start := time.Now()
		rows, err := b.Store.Bookings.ListForMatching(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		matches := (Matcher{}).Match(SearchFeatures{RestaurantName: "Пушкине"}, rows, start)
		prefs, err := b.Store.Preferences.ListActive(ctx, 1)
		if err != nil || len(matches.Bookings) != 100 || len(prefs) != 50 {
			t.Fatal("bad fixture")
		}
		if time.Since(start) > 500*time.Millisecond {
			slow++
		}
	}
	if slow > 5 {
		t.Fatal("offline search exceeded threshold")
	}
}

func TestFR06ExplicitVenueMustBeKnownAndEqual(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, Moscow)
	booking := func(id, venue string, hours int) entity.Booking {
		return entity.Booking{ID: id, Status: "confirmed", BookingDraft: entity.BookingDraft{Restaurant: "Сосны", VenueType: venue, StartsAt: now.Add(time.Duration(hours) * time.Hour)}}
	}
	for _, venue := range []struct{ kind, word string }{{"restaurant", "в ресторане"}, {"cafe", "в кафе"}, {"bar", "в баре"}} {
		t.Run(venue.kind, func(t *testing.T) {
			unknown := []entity.Booking{booking("legacy", "", 2), booking("unknown", "unknown", 3), booking("past-unknown", "unknown", -1)}
			for _, f := range []SearchFeatures{{VenueType: venue.kind}, {RestaurantName: venue.word}, {RestaurantName: "Соснах", VenueType: venue.kind}} {
				result := (Matcher{}).Match(f, unknown, now)
				if result.Kind != None || len(result.Bookings) != 0 {
					t.Errorf("%+v admitted untyped bookings: %+v", f, result)
				}
			}
			f := SearchFeatures{VenueType: venue.kind, RestaurantName: "Сосны"}
			rows := append(unknown, booking("past", venue.kind, -2))
			check := func(want MatchKind, ids ...string) {
				t.Helper()
				got := (Matcher{}).Match(f, rows, now)
				if got.Kind != want || len(got.Bookings) != len(ids) {
					t.Fatalf("expected %s %v, got %+v", want, ids, got)
				}
				for i, id := range ids {
					if got.Bookings[i].ID != id {
						t.Fatalf("expected IDs %v, got %+v", ids, got)
					}
				}
			}
			check(Past, "past")
			rows = append(rows, booking("later", venue.kind, 6))
			check(One, "later")
			rows = append(rows, booking("first", venue.kind, 5))
			check(Several, "first", "later")
			f.Time = "18:00"
			check(One, "later")
			f.Time = "14:00"
			check(None)
			f.VenueType = ""
			check(One, "legacy")
			f = SearchFeatures{RestaurantName: "Соснах"}
			check(Several, "legacy", "unknown", "first", "later")
			f.Time = "11:00"
			check(Past, "past-unknown")
		})
	}
}

func TestFR06RestaurantMoveIgnoresUntypedCandidate(t *testing.T) {
	for _, number := range []string{"70000000000", "70000000001"} {
		b, m, caller, user := fixture()
		var d Dialog
		b.Model = forbiddenModel{m, t}
		send(t, b, &d, user, "Забронируй столик в ресторане Сосны на завтра в 19:00 на двоих, телефон "+number)
		original := d.Task.Booking
		if original.VenueType != "restaurant" || original.Restaurant != "Сосны" || original.Phone != number {
			t.Fatalf("incomplete simple booking: %+v", original)
		}
		complete(t, b, &d, user, "farewell")
		stored, err := b.Store.Bookings.Get(t.Context(), user.UserID, original.ID)
		if err != nil || stored.VenueType != "restaurant" {
			t.Fatal("venue type lost when saving", err)
		}
		untyped := *stored
		untyped.ID = id()
		untyped.VenueType = "unknown"
		if err := b.Store.Bookings.Create(t.Context(), &untyped, &entity.BookingChange{ID: id(), UserID: user.UserID, BookingID: untyped.ID}); err != nil {
			t.Fatal(err)
		}
		b.Model = m
		m.intent = Intent{Type: entity.Reschedule, VenueType: "restaurant", ShiftMinutes: 60}
		send(t, b, &d, user, "Перенеси встречу в ресторане на час позже")
		if d.Task.Booking.ID != original.ID || d.Task.Booking.StartsAt.Sub(original.StartsAt) != time.Hour || caller.calls != 1 {
			t.Fatal("incorrect match, time shift or unconfirmed call")
		}
		m.intent.VenueType = ""
		r := b.HandleMessage(t.Context(), &d, user, input("Перенеси встречу на час позже"))
		if r.Text != "Какую бронь?" || len(r.Rows) != 2 || caller.calls != 1 {
			t.Fatal("untyped request must preserve the choice")
		}
	}
}
