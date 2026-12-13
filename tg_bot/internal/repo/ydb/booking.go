package ydb

import (
	"context"
	"encoding/json"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/ydb/logic"

	"github.com/ydb-platform/ydb-go-sdk/v3/table/result"
	"github.com/ydb-platform/ydb-go-sdk/v3/table/types"
)

type BookingRepository struct{ c *Client }

const bookingsQuery = `SELECT user_id,booking_id,restaurant_name,restaurant_norm,restaurant_phone,address,venue_type,starts_at,
 guests,user_name,preferences,status,last_call_id,created_at,updated_at,started_at
 FROM bookings WHERE user_id=$user_id AND deleted_at IS NULL`
const confirmed = " AND status = 'confirmed'u"
const active = confirmed + " AND starts_at > $now"

func bookingRow(r result.Result) (b entity.Booking, err error) {
	var prefs []byte
	err = r.ScanWithDefaults(&b.UserID, &b.ID, &b.Restaurant, &b.RestaurantNorm, &b.Phone, &b.Address, &b.VenueType, &b.StartsAt, &b.Guests,
		&b.UserName, &prefs, &b.Status, &b.LastCallID, &b.CreatedAt, &b.UpdatedAt, &b.StartedAt)
	if err == nil && len(prefs) > 0 {
		err = json.Unmarshal(prefs, &b.Preferences)
	}
	return b, err
}

func (r *BookingRepository) Get(ctx context.Context, id int64, key string) (*entity.Booking, error) {
	p := uid(id)
	p["key"] = text(key)
	rows, err := read(ctx, r.c, bookingsQuery+" AND booking_id=$key;", p, bookingRow)
	return first(rows, err, repo.ErrBookingNotFound)
}

func (r *BookingRepository) ListActive(ctx context.Context, id int64, now time.Time) ([]entity.Booking, error) {
	p := uid(id)
	p["now"] = timestamp(now)
	return read(ctx, r.c, bookingsQuery+active+" ORDER BY starts_at, booking_id;", p, bookingRow)
}

func (r *BookingRepository) CountActive(ctx context.Context, id int64, now time.Time) (int, error) {
	p := uid(id)
	p["now"] = timestamp(now)
	rows, err := read(ctx, r.c, "SELECT COUNT(*) FROM bookings WHERE user_id=$user_id AND deleted_at IS NULL"+active+";", p,
		func(res result.Result) (int, error) {
			var n uint64
			err := res.ScanWithDefaults(&n)
			return int(n), err
		})
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	return rows[0], nil
}

func (r *BookingRepository) ListForMatching(ctx context.Context, id int64) ([]entity.Booking, error) {
	return read(ctx, r.c, bookingsQuery+confirmed+" ORDER BY starts_at, booking_id;", uid(id), bookingRow)
}

func (r *BookingRepository) LastInRestaurant(ctx context.Context, id int64, norm string) (*entity.Booking, error) {
	p := uid(id)
	p["norm"] = text(norm)
	rows, err := read(ctx, r.c, bookingsQuery+" AND restaurant_norm=$norm ORDER BY created_at DESC, booking_id DESC LIMIT 1;", p, bookingRow)
	return first(rows, err, repo.ErrBookingNotFound)
}

func bookingParams(b *entity.Booking) args {
	y, m, d := b.StartsAt.In(logic.Moscow).Date()
	return args{"user_id": types.Int64Value(b.UserID), "booking_id": text(b.ID), "restaurant_name": text(b.Restaurant),
		"restaurant_norm": text(b.RestaurantNorm), "restaurant_phone": text(b.Phone), "address": text(b.Address), "venue_type": text(b.VenueType),
		"starts_at": timestamp(b.StartsAt), "starts_at_local": types.DateValueFromTime(time.Date(y, m, d, 0, 0, 0, 0, time.UTC)),
		"guests": types.Uint32Value(b.Guests), "user_name": text(b.UserName), "preferences": jsonParam(b.Preferences),
		"status": text(b.Status), "last_call_id": text(b.LastCallID), "created_at": timestamp(b.CreatedAt), "updated_at": timestamp(b.UpdatedAt),
		"started_at": timestamp(b.StartedAt)}
}

func (tx transaction) history(h *entity.BookingChange) error {
	old, next := h.OldParams, h.NewParams
	// Do not copy free-form prompts into historical records.
	old.Context, next.Context = "", ""
	return tx.save("INSERT", "booking_history", args{
		"user_id": types.Int64Value(h.UserID), "booking_id": text(h.BookingID), "entry_id": text(h.ID),
		"action": text(string(h.Action)), "old_params": jsonParam(old), "new_params": jsonParam(next), "call_id": text(h.CallID),
		"outcome": text(h.Outcome), "outcome_reason": text(h.OutcomeReason), "created_at": timestamp(h.CreatedAt), "started_at": timestamp(h.StartedAt)})
}

func (tx transaction) existing(id int64, h *entity.BookingChange, update bool) error {
	if h.UserID != id {
		return repo.ErrBookingNotFound
	}
	p := uid(id)
	p["key"] = text(h.BookingID)
	found := false
	err := tx.run(bookingsQuery+" AND booking_id=$key;", p, func(res result.Result) error {
		b, err := bookingRow(res)
		if err != nil {
			return err
		}
		found = true
		if update && !logic.Matches(b, h) {
			return repo.ErrVersionConflict
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return repo.ErrBookingNotFound
	}
	return nil
}

func (r *BookingRepository) save(ctx context.Context, b *entity.Booking, h *entity.BookingChange, create bool) error {
	if b == nil || h == nil || b.UserID != h.UserID || b.ID != h.BookingID || b.ID == "" || h.ID == "" {
		return repo.ErrBookingNotFound
	}
	return r.c.write(ctx, func(tx transaction) error {
		op := "INSERT"
		if create {
			if err := tx.guard(b.UserID, b.StartedAt, b.CreatedAt); err != nil {
				return err
			}
		} else {
			if err := tx.existing(b.UserID, h, true); err != nil {
				return err
			}
			op = "UPSERT"
		}
		if err := tx.save(op, "bookings", bookingParams(b)); err != nil {
			return err
		}
		return tx.history(h)
	})
}

func (r *BookingRepository) Create(ctx context.Context, b *entity.Booking, h *entity.BookingChange) error {
	return r.save(ctx, b, h, true)
}

func (r *BookingRepository) Update(ctx context.Context, b *entity.Booking, h *entity.BookingChange) error {
	return r.save(ctx, b, h, false)
}

func (r *BookingRepository) AppendHistory(ctx context.Context, id int64, h *entity.BookingChange) error {
	if h == nil || h.ID == "" {
		return repo.ErrBookingNotFound
	}
	return r.c.write(ctx, func(tx transaction) error {
		if err := tx.existing(id, h, false); err != nil {
			return err
		}
		return tx.history(h)
	})
}

func (r *BookingRepository) History(ctx context.Context, id int64, key string) ([]entity.BookingChange, error) {
	p := uid(id)
	p["key"] = text(key)
	q := `SELECT user_id,booking_id,entry_id,action,old_params,new_params,call_id,outcome,outcome_reason,created_at,started_at
 FROM booking_history WHERE user_id=$user_id AND booking_id=$key AND deleted_at IS NULL ORDER BY created_at DESC,entry_id DESC;`
	rows, err := read(ctx, r.c, q, p, func(res result.Result) (h entity.BookingChange, err error) {
		var old, next []byte
		var action string
		err = res.ScanWithDefaults(&h.UserID, &h.BookingID, &h.ID, &action, &old, &next, &h.CallID, &h.Outcome, &h.OutcomeReason, &h.CreatedAt, &h.StartedAt)
		h.Action = entity.HistoryAction(action)
		if err == nil {
			err = json.Unmarshal(old, &h.OldParams)
		}
		if err == nil {
			err = json.Unmarshal(next, &h.NewParams)
		}
		return h, err
	})
	if err == nil && len(rows) == 0 {
		return nil, repo.ErrBookingNotFound
	}
	return rows, err
}
