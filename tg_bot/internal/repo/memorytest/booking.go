package memorytest

import (
	"cmp"
	"context"
	"slices"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/ydb/logic"
)

func copyBooking(b entity.Booking) entity.Booking {
	b.Preferences = slices.Clone(b.Preferences)
	b.Context = ""
	return b
}

func copyHistory(h entity.BookingChange) entity.BookingChange {
	h.OldParams.Preferences = slices.Clone(h.OldParams.Preferences)
	h.NewParams.Preferences = slices.Clone(h.NewParams.Preferences)
	h.OldParams.Context, h.NewParams.Context = "", ""
	return h
}

func (r bookings) save(b *entity.Booking, h *entity.BookingChange, create bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b == nil || h == nil || b.UserID != h.UserID || b.ID != h.BookingID || b.ID == "" || h.ID == "" {
		return repo.ErrBookingNotFound
	}
	p := r.profile(b.UserID)
	old, found := p.bookings[b.ID]
	if create {
		if p.stale(b.StartedAt, b.CreatedAt) {
			return repo.ErrMemoryCleared
		}
		if found {
			return repo.ErrVersionConflict
		}
	} else {
		if !found {
			return repo.ErrBookingNotFound
		}
		if !logic.Matches(old, h) {
			return repo.ErrVersionConflict
		}
	}
	if err := p.appendHistory(h); err != nil {
		return err
	}
	p.bookings[b.ID] = copyBooking(*b)
	return nil
}

func (r bookings) Create(ctx context.Context, b *entity.Booking, h *entity.BookingChange) error {
	return r.save(b, h, true)
}

func (r bookings) Update(ctx context.Context, b *entity.Booking, h *entity.BookingChange) error {
	return r.save(b, h, false)
}

func (r bookings) Get(ctx context.Context, id int64, key string) (*entity.Booking, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, found := r.profile(id).bookings[key]
	if !found {
		return nil, repo.ErrBookingNotFound
	}
	b = copyBooking(b)
	return &b, nil
}

func (r bookings) ListForMatching(ctx context.Context, id int64) ([]entity.Booking, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []entity.Booking{}
	for _, b := range r.profile(id).bookings {
		if b.Status == "confirmed" {
			out = append(out, copyBooking(b))
		}
	}
	slices.SortFunc(out, func(a, b entity.Booking) int { return cmp.Or(a.StartsAt.Compare(b.StartsAt), cmp.Compare(a.ID, b.ID)) })
	return out, nil
}

func (r bookings) ListActive(ctx context.Context, id int64, now time.Time) ([]entity.Booking, error) {
	rows, err := r.ListForMatching(ctx, id)
	return slices.DeleteFunc(rows, func(b entity.Booking) bool { return !b.StartsAt.After(now) }), err
}

func (r bookings) CountActive(ctx context.Context, id int64, now time.Time) (int, error) {
	out, err := r.ListActive(ctx, id, now)
	return len(out), err
}

func (r bookings) LastInRestaurant(ctx context.Context, id int64, norm string) (*entity.Booking, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var last *entity.Booking
	for _, b := range r.profile(id).bookings {
		if b.RestaurantNorm == norm && (last == nil || b.CreatedAt.After(last.CreatedAt) || b.CreatedAt.Equal(last.CreatedAt) && b.ID > last.ID) {
			v := copyBooking(b)
			last = &v
		}
	}
	if last == nil {
		return nil, repo.ErrBookingNotFound
	}
	return last, nil
}

func (p *profile) appendHistory(h *entity.BookingChange) error {
	for _, old := range p.history[h.BookingID] {
		if h.ID == old.ID {
			return repo.ErrVersionConflict
		}
	}
	p.history[h.BookingID] = append(p.history[h.BookingID], copyHistory(*h))
	return nil
}

func (r bookings) AppendHistory(ctx context.Context, id int64, h *entity.BookingChange) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.profile(id)
	if h == nil || id != h.UserID || h.ID == "" {
		return repo.ErrBookingNotFound
	}
	if _, ok := p.bookings[h.BookingID]; !ok {
		return repo.ErrBookingNotFound
	}
	return p.appendHistory(h)
}

func (r bookings) History(ctx context.Context, id int64, key string) ([]entity.BookingChange, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []entity.BookingChange
	for _, h := range r.profile(id).history[key] {
		out = append(out, copyHistory(h))
	}
	if len(out) == 0 {
		return nil, repo.ErrBookingNotFound
	}
	slices.SortFunc(out, func(a, b entity.BookingChange) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	return out, nil
}
