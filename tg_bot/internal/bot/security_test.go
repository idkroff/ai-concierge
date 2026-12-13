package bot

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tg_bot/config"
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/repo/memorytest"
	"tg_bot/internal/usecase"
)

func TestSingleInvite(t *testing.T) {
	h := Handler{cfg: &config.Config{AccessCode: "invite", AllowedUsers: map[int64]bool{99: true}}}
	if h.allowed(1, "") || h.allowed(1, "invite!") || !h.allowed(99, "") {
		t.Fatal("access control")
	}
	var wg sync.WaitGroup
	var n atomic.Int64
	for i := int64(1); i <= 20; i++ {
		wg.Go(func() {
			if h.allowed(i, "invite") {
				n.Add(1)
			}
		})
	}
	wg.Wait()
	if n.Load() != 1 || !h.allowed(h.invited.Load(), "") {
		t.Fatal("invite race")
	}
}

func TestTC03TC27TC33UserIsolation(t *testing.T) {
	ctx := t.Context()
	store := memorytest.New()
	h := NewHandler(ctx, &config.Config{}, store, nil, nil)
	row := entity.Booking{UserID: 1, ID: "book", Status: "confirmed", BookingDraft: entity.BookingDraft{Restaurant: "Пушкин", StartsAt: time.Now().Add(time.Hour)}}
	if err := store.Bookings.Create(ctx, &row, &entity.BookingChange{ID: "create", UserID: 1, BookingID: "book"}); err != nil {
		t.Fatal(err)
	}
	p := entity.Preference{UserID: 1, ID: "pref", Version: 1, FactKey: "fact", Category: entity.Hall, Value: "зал", IsActive: true, SourceRef: "manual", CreatedAt: time.Now()}
	if err := store.Preferences.AddVersion(ctx, &p, ""); err != nil {
		t.Fatal(err)
	}
	if h.bookings(ctx, 2).Text != "Активных броней нет" || len(h.bookings(ctx, 1).Rows) != 1 {
		t.Fatal("bookings")
	}
	for _, key := range []string{"pd", "pe", "pf"} {
		r := h.fact(ctx, h.session(2), 2, key, p.ID)
		if r.Text != usecase.MissingFact {
			t.Fatal(r)
		}
	}
	s := h.session(1)
	h.warning(ctx, 1, s)
	nonce := s.ForgetNonce
	if r := h.erase(ctx, s, 1, "fa", ""); r.Text != usecase.Closed {
		t.Fatal(r)
	}
	h.erase(ctx, s, 1, "fn", nonce)
	if r := h.erase(ctx, s, 1, "fa", nonce); r.Text != usecase.Closed {
		t.Fatal("replayed nonce")
	}
	if len(h.preferences(ctx, 1, 0).Rows) != 1 {
		t.Fatal("before clear")
	}
	h.warning(ctx, 1, s)
	if r := h.erase(ctx, s, 1, "fa", s.ForgetNonce); r.Text != "Память очищена" {
		t.Fatal(r)
	}
	if len(h.preferences(ctx, 1, 0).Rows) != 0 || len(h.bookings(ctx, 1).Rows) != 0 {
		t.Fatal("after clear")
	}
}

func TestPreferencePages(t *testing.T) {
	store := memorytest.New()
	h := NewHandler(t.Context(), &config.Config{}, store, nil, nil)
	for i := range 23 {
		id := fmt.Sprintf("p%02d", i)
		p := entity.Preference{UserID: 1, ID: id, FactKey: id, Version: 1, Category: entity.Menu, Value: id, NormKey: id, SourceRef: "manual", IsActive: true, CreatedAt: time.Now()}
		if err := store.Preferences.AddVersion(t.Context(), &p, ""); err != nil {
			t.Fatal(err)
		}
	}
	for i, n := range []int{10, 10, 3} {
		r := h.preferences(t.Context(), 1, i)
		if len(r.Rows) != n+1 || r.Rows[0][0].Data != fmt.Sprintf("p%02d", 10*i) {
			t.Fatal(r)
		}
	}
}

func TestForgetRequiresFreshWarning(t *testing.T) {
	store := memorytest.New()
	ctx := t.Context()
	h := NewHandler(ctx, &config.Config{}, store, nil, nil)
	s := h.session(1)
	h.warning(ctx, 1, s)
	old := s.ForgetNonce
	row := entity.Booking{UserID: 1, ID: "book", Status: "confirmed", BookingDraft: entity.BookingDraft{Restaurant: "Сосны", StartsAt: time.Now().Add(time.Hour)}}
	if err := store.Bookings.Create(ctx, &row, &entity.BookingChange{ID: "create", UserID: 1, BookingID: "book"}); err != nil {
		t.Fatal(err)
	}
	r := h.erase(ctx, s, 1, "fa", old)
	if len(r.Rows) == 0 || old == s.ForgetNonce || s.ForgetCount != 1 {
		t.Fatal("stale warning erased a new booking")
	}
	if _, err := store.Bookings.Get(ctx, 1, row.ID); err != nil {
		t.Fatal(err)
	}
	if r = h.erase(ctx, s, 1, "fa", s.ForgetNonce); r.Text != "Память очищена" {
		t.Fatal(r)
	}
}
