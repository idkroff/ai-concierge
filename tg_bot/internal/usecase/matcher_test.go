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
