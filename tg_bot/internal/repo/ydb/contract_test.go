package ydb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/memorytest"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func expect(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func exampleBooking(id int64, key string, at time.Time) (entity.Booking, entity.BookingChange) {
	d := entity.BookingDraft{Restaurant: "Тестовый ресторан", RestaurantNorm: "тест", Phone: "+70000000000", Address: "Тестовый адрес", VenueType: "restaurant",
		StartsAt: at.Add(24 * time.Hour), Guests: 2, Preferences: []string{"тихий зал"}}
	call := "call-" + key
	return entity.Booking{UserID: id, ID: key, BookingDraft: d, UserName: "Тест", Status: "confirmed", LastCallID: call, CreatedAt: at, UpdatedAt: at, StartedAt: at},
		entity.BookingChange{UserID: id, ID: "created-" + key, BookingID: key, NewParams: d, Action: "created", CallID: call, Outcome: "agreed", StartedAt: at, CreatedAt: at}
}

func exampleFact(id int64, key string, at time.Time) entity.Preference {
	return entity.Preference{UserID: id, ID: key, FactKey: key, Version: 1, Category: entity.Hall, Value: "зал " + key, ValueNormalized: "зал " + key,
		NormKey: key, Embedding: []float32{0.25, -0.75}, SourceType: "message", SourceRef: "test:1", SourceQuote: "Всегда прошу тихий зал", IsActive: true, StartedAt: at, CreatedAt: at}
}

func TestOfflineStore(t *testing.T) { contracts(t, memorytest.New()) }
func contracts(t *testing.T, s *repo.Store) {
	const a, b int64 = 1001, 1002
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond)
	t.Run("quota", func(t *testing.T) {
		_, err := s.Users.Get(ctx, a)
		expect(t, err, repo.ErrUserNotFound)
		user := entity.User{UserID: a, Name: "Тест", Phone: "+70000000000", InteractiveMode: true}
		must(t, s.Users.Save(ctx, user))
		got, err := s.Users.Get(ctx, a)
		must(t, err)
		if user != got {
			t.Fatal("user mismatch")
		}
		var wg sync.WaitGroup
		tokens := make(chan string, 10)
		for range 10 {
			wg.Go(func() {
				tok, err := s.Calls.Reserve(ctx, a, 3)
				if err != nil {
					t.Error(err)
				}
				if tok != "" {
					tokens <- tok
				}
			})
		}
		wg.Wait()
		close(tokens)
		if n := len(tokens); n != 3 {
			t.Fatalf("reserved %d calls", n)
		}
		first, second := <-tokens, <-tokens
		must(t, s.Calls.Release(ctx, b, first))
		must(t, s.Calls.Release(ctx, a, first))
		must(t, s.Calls.Release(ctx, a, first))
		assertCount(t, s, a, 2)
		for _, floor := range []uint32{3, 3, 1} {
			must(t, s.Calls.EnsureAtLeast(ctx, a, floor))
			assertCount(t, s, a, 3)
		}
		must(t, s.Calls.Reset(ctx, a))
		must(t, s.Calls.Increment(ctx, a))
		must(t, s.Calls.Release(ctx, a, second))
		assertCount(t, s, a, 1)
	})
	t.Run("caller_owned_reservations", func(t *testing.T) {
		r, ok := s.Calls.(interface {
			ReserveToken(context.Context, int64, uint32, string) (bool, error)
		})
		if !ok {
			t.Fatal("missing caller-owned reservations")
		}
		const owner int64 = 5001
		const token = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		for _, invalid := range []string{"", " ", string(make([]byte, 129)), string([]byte{0xff})} {
			if accepted, err := r.ReserveToken(ctx, owner, 1, invalid); accepted || err == nil {
				t.Fatal("invalid token accepted")
			}
		}
		assertCount(t, s, owner, 0)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				accepted, err := r.ReserveToken(ctx, owner, 1, token)
				if err != nil || !accepted {
					t.Errorf("same reservation rejected: %v", err)
				}
			})
		}
		wg.Wait()
		assertCount(t, s, owner, 1)
		if accepted, err := r.ReserveToken(ctx, owner, 1, "other"); err != nil || accepted {
			t.Fatal("exceeded quota")
		}
		must(t, s.Calls.Release(ctx, owner+1, token))
		assertCount(t, s, owner, 1)
		must(t, s.Calls.Release(ctx, owner, token))
		must(t, s.Calls.Release(ctx, owner, token))
		assertCount(t, s, owner, 0)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if accepted, err := r.ReserveToken(cancelled, owner, 1, "cancelled"); accepted || err == nil {
			t.Fatal("cancelled reservation succeeded")
		}
		assertCount(t, s, owner, 0)
	})
	t.Run("bookings", func(t *testing.T) {
		row, h := exampleBooking(a, "one", at)
		must(t, s.Bookings.Create(ctx, &row, &h))
		check, err := s.Bookings.Get(ctx, a, row.ID)
		must(t, err)
		if check.Phone != row.Phone || check.Address != row.Address || check.Guests != 2 || !check.StartsAt.Equal(row.StartsAt) || !slices.Equal(check.Preferences, row.Preferences) {
			t.Fatal("booking round trip")
		}
		for _, status := range []string{"confirmed", "rejected", "no_answer", "cancelled", "past"} {
			other, first := exampleBooking(a, status, at.Add(-time.Hour))
			other.Status = status
			if status == "past" {
				other.Status = "confirmed"
				other.StartsAt = at.Add(-time.Hour)
			}
			must(t, s.Bookings.Create(ctx, &other, &first))
		}
		active, err := s.Bookings.ListActive(ctx, a, at)
		must(t, err)
		if len(active) != 2 || active[0].ID != "confirmed" || active[1].ID != "one" {
			t.Fatal("active list")
		}
		all, err := s.Bookings.ListForMatching(ctx, a)
		must(t, err)
		if len(all) != 3 {
			t.Fatal("matching list")
		}
		last, err := s.Bookings.LastInRestaurant(ctx, a, "тест")
		must(t, err)
		if last.ID != "one" {
			t.Fatal("wrong last booking")
		}
		h.OldParams = row.BookingDraft
		row.StartsAt = row.StartsAt.Add(time.Hour)
		h.Action = "reschedule"
		h.NewParams = row.BookingDraft
		h.CreatedAt = at.Add(time.Second)
		if s.Bookings.Update(ctx, &row, &h) == nil {
			t.Fatal("duplicate history must roll back")
		}
		check, err = s.Bookings.Get(ctx, a, "one")
		must(t, err)
		if !check.StartsAt.Equal(h.OldParams.StartsAt) {
			t.Fatal("partial booking change")
		}
		h.ID = "reschedule"
		must(t, s.Bookings.Update(ctx, &row, &h))
		h.ID = "stale"
		expect(t, s.Bookings.Update(ctx, &row, &h), repo.ErrVersionConflict)
		h.ID, h.Action, h.Outcome = "attempt", "cancel", "refused"
		h.CreatedAt = at.Add(2 * time.Second)
		must(t, s.Bookings.AppendHistory(ctx, a, &h))
		history, err := s.Bookings.History(ctx, a, row.ID)
		must(t, err)
		if len(history) != 3 || history[0].ID != "attempt" || history[1].NewParams.StartsAt.Sub(history[1].OldParams.StartsAt) != time.Hour {
			t.Fatal("history order or values")
		}
		_, err = s.Bookings.Get(ctx, b, row.ID)
		expect(t, err, repo.ErrBookingNotFound)
		_, err = s.Bookings.History(ctx, b, row.ID)
		expect(t, err, repo.ErrBookingNotFound)
		_, err = s.Bookings.LastInRestaurant(ctx, b, "тест")
		expect(t, err, repo.ErrBookingNotFound)
		expect(t, s.Bookings.AppendHistory(ctx, b, &h), repo.ErrBookingNotFound)
		row.UserID = b
		expect(t, s.Bookings.Update(ctx, &row, &h), repo.ErrBookingNotFound)
	})
	t.Run("facts", func(t *testing.T) {
		p := exampleFact(a, "one", at)
		must(t, s.Preferences.AddVersion(ctx, &p, ""))
		v := exampleFact(a, "two", at)
		expect(t, s.Preferences.AddVersion(ctx, &v, ""), repo.ErrVersionConflict)
		v.FactKey, v.Version, v.SourceType, v.SourceRef = p.FactKey, 2, "manual", "manual"
		must(t, s.Preferences.AddVersion(ctx, &v, p.ID))
		_, err := s.Preferences.Get(ctx, b, v.ID)
		expect(t, err, repo.ErrPreferenceNotFound)
		_, err = s.Preferences.ForgetVersion(ctx, b, v.ID)
		expect(t, err, repo.ErrPreferenceNotFound)
		expect(t, s.Preferences.DeleteFact(ctx, b, p.FactKey), repo.ErrPreferenceNotFound)
		_, err = s.Preferences.Get(ctx, a, p.ID)
		expect(t, err, repo.ErrPreferenceNotFound)
		reverted, err := s.Preferences.ForgetVersion(ctx, a, v.ID)
		must(t, err)
		if reverted == nil || reverted.ID != p.ID || !reverted.IsActive || !slices.Equal(reverted.Embedding, p.Embedding) {
			t.Fatal("lost preceding version")
		}
		must(t, s.Preferences.AddVersion(ctx, &v, p.ID))
		must(t, s.Preferences.DeleteFact(ctx, a, p.FactKey))
		for i := range 2 {
			m := exampleFact(a, fmt.Sprint("menu", i), at)
			m.Category = entity.Menu
			must(t, s.Preferences.AddVersion(ctx, &m, ""))
		}
		rows, err := s.Preferences.ListActiveByCategory(ctx, a, entity.Menu)
		must(t, err)
		if len(rows) != 2 {
			t.Fatal("multiple menu entries")
		}
		rows, err = s.Preferences.ListActive(ctx, b)
		must(t, err)
		if len(rows) != 0 {
			t.Fatal("cross-user read")
		}
	})
	t.Run("erase", func(t *testing.T) {
		tr := &entity.CallTranscript{UserID: a, CallID: "call-one", TaskID: "task", TaskType: entity.NewBooking, BookingID: "one", CreatedAt: at, StartedAt: at, Transcript: []entity.TranscriptEntry{{Role: "callee", Text: "Да"}}}
		must(t, s.Transcripts.Save(ctx, tr))
		events := []entity.Event{{ID: "event-one", UserID: a, TS: at, Type: "task_confirmed", TaskID: "task", Attrs: map[string]any{"messages_in_task": 1}}, {ID: "event-two", UserID: b, TS: at, Type: "message_received"}}
		must(t, s.Events.WriteBatch(ctx, events))
		foreign := exampleFact(b, "keep", at)
		must(t, s.Preferences.AddVersion(ctx, &foreign, ""))
		must(t, s.Eraser.EraseUser(ctx, a))
		got, err := s.Bookings.CountActive(ctx, a, at)
		must(t, err)
		prefs, err := s.Preferences.ListActive(ctx, a)
		must(t, err)
		if got != 0 || len(prefs) != 0 {
			t.Fatal("visible after erase")
		}
		_, err = s.Bookings.History(ctx, a, "one")
		expect(t, err, repo.ErrBookingNotFound)
		assertCount(t, s, a, 1)
		user, err := s.Users.Get(ctx, a)
		must(t, err)
		must(t, s.Users.Save(ctx, user))
		expect(t, s.Transcripts.Save(ctx, tr), repo.ErrMemoryCleared)
		x, h := exampleBooking(a, "late", at)
		x.CreatedAt = time.Now()
		expect(t, s.Bookings.Create(ctx, &x, &h), repo.ErrMemoryCleared)
		p := exampleFact(a, "late", at)
		p.CreatedAt = time.Now()
		expect(t, s.Preferences.AddVersion(ctx, &p, ""), repo.ErrMemoryCleared)
		must(t, s.Events.WriteBatch(ctx, events))
		fresh, h := exampleBooking(a, "fresh", time.Now())
		must(t, s.Bookings.Create(ctx, &fresh, &h))
		_, err = s.Eraser.Purge(ctx)
		must(t, err)
		_, err = s.Bookings.Get(ctx, a, "fresh")
		must(t, err)
		_, err = s.Preferences.Get(ctx, b, "keep")
		must(t, err)
		expect(t, s.Transcripts.Save(ctx, tr), repo.ErrMemoryCleared)
	})
}

func assertCount(t *testing.T, s *repo.Store, id int64, want uint32) {
	t.Helper()
	n, err := s.Calls.GetTodayCount(context.Background(), id)
	must(t, err)
	if n != want {
		t.Fatalf("count=%d, want %d", n, want)
	}
}

// Both legal serial orders leave the old message invisible: writes that finish
// first are removed, writes that finish later are rejected by the watermark.
func TestConcurrentErase(t *testing.T) {
	ctx := t.Context()
	s := memorytest.New()
	const id int64 = 77
	at := time.Now().Add(-time.Minute)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 32 {
		wg.Go(func() {
			p := exampleFact(id, fmt.Sprintf("pref-%d", i), at)
			p.Category = entity.Menu
			<-start
			if err := s.Preferences.AddVersion(ctx, &p, ""); err != nil && !errors.Is(err, repo.ErrMemoryCleared) {
				t.Error(err)
			}
			tr := entity.CallTranscript{UserID: id, CallID: fmt.Sprint(i), StartedAt: at, CreatedAt: time.Now()}
			if err := s.Transcripts.Save(ctx, &tr); err != nil && !errors.Is(err, repo.ErrMemoryCleared) {
				t.Error(err)
			}
			if err := s.Events.WriteBatch(ctx, []entity.Event{{ID: fmt.Sprint(i), TS: time.Now(), StartedAt: at, Type: "call_result", UserID: id}}); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	must(t, s.Eraser.EraseUser(ctx, id))
	wg.Wait()
	facts, err := s.Preferences.ListActive(ctx, id)
	must(t, err)
	if len(facts) != 0 || len(memorytest.Transcripts(s, id)) != 0 {
		t.Fatal("late write resurrected memory")
	}
	for _, e := range memorytest.Events(s) {
		if e.UserID == id {
			t.Fatal("late event restored user key")
		}
	}
}

func TestConcurrentFactVersion(t *testing.T) {
	ctx := t.Context()
	s := memorytest.New()
	const id int64 = 99
	old := exampleFact(id, "original", time.Now())
	must(t, s.Preferences.AddVersion(ctx, &old, ""))
	var wg sync.WaitGroup
	wins := make(chan string, 10)
	for i := range 10 {
		wg.Go(func() {
			next := exampleFact(id, fmt.Sprintf("update-%d", i), time.Now())
			next.Version, next.FactKey = 2, old.FactKey
			err := s.Preferences.AddVersion(ctx, &next, old.ID)
			if err == nil {
				wins <- next.ID
			} else if !errors.Is(err, repo.ErrVersionConflict) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	close(wins)
	if len(wins) != 1 {
		t.Fatalf("%d winning versions", len(wins))
	}
	rows, err := s.Preferences.ListActive(ctx, id)
	must(t, err)
	if len(rows) != 1 || rows[0].ID != <-wins {
		t.Fatal("ambiguous active version")
	}
	restored, err := s.Preferences.ForgetVersion(ctx, id, rows[0].ID)
	must(t, err)
	if restored == nil || restored.ID != old.ID {
		t.Fatal("concurrent update broke version chain")
	}
}
