package logic

import "tg_bot/internal/domain/entity"

// The task can finish after a concurrent reschedule or cancellation.
func Matches(b entity.Booking, h *entity.BookingChange) bool {
	return b.Status == "confirmed" && b.StartsAt.UnixMicro() == h.OldParams.StartsAt.UnixMicro() && b.Guests == h.OldParams.Guests
}
