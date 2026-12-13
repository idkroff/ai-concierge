package repo

import (
	"context"
	"errors"
	"time"

	"tg_bot/internal/domain/entity"
)

var (
	ErrBookingNotFound    = errors.New("booking not found")
	ErrPreferenceNotFound = errors.New("preference not found")
	ErrVersionConflict    = errors.New("active version already exists")
	ErrMemoryCleared      = errors.New("memory cleared")
)

type BookingRepository interface {
	Create(ctx context.Context, b *entity.Booking, created *entity.BookingChange) error
	Get(ctx context.Context, userID int64, id string) (*entity.Booking, error)
	ListActive(ctx context.Context, userID int64, now time.Time) ([]entity.Booking, error)
	ListForMatching(ctx context.Context, userID int64) ([]entity.Booking, error) // активные + прошедшие confirmed
	LastInRestaurant(ctx context.Context, userID int64, restaurantNorm string) (*entity.Booking, error)
	Update(ctx context.Context, b *entity.Booking, change *entity.BookingChange) error   // одна транзакция
	AppendHistory(ctx context.Context, userID int64, change *entity.BookingChange) error // неудачная попытка
	History(ctx context.Context, userID int64, id string) ([]entity.BookingChange, error)
	CountActive(ctx context.Context, userID int64, now time.Time) (int, error)
}

type PreferenceRepository interface {
	ListActive(ctx context.Context, userID int64) ([]entity.Preference, error)
	ListActiveByCategory(ctx context.Context, userID int64, cats ...entity.PrefCategory) ([]entity.Preference, error)
	Get(ctx context.Context, userID int64, id string) (*entity.Preference, error)
	AddVersion(ctx context.Context, p *entity.Preference, replaces string) error // tx + проверка инварианта → ErrVersionConflict
	ForgetVersion(ctx context.Context, userID int64, id string) (reactivated *entity.Preference, err error)
	DeleteFact(ctx context.Context, userID int64, factKey string) error
}

type TranscriptRepository interface {
	Save(ctx context.Context, t *entity.CallTranscript) error
}

type EventRepository interface {
	WriteBatch(ctx context.Context, evs []entity.Event) error
}

type MemoryEraser interface {
	EraseUser(ctx context.Context, userID int64) error
	Purge(ctx context.Context) (int, error)
} // §3.6: шаги 1–2 (anon-ключ не возвращается) и шаг 4

type Store struct {
	Bookings    BookingRepository
	Preferences PreferenceRepository
	Events      EventRepository
	Transcripts TranscriptRepository
	Eraser      MemoryEraser
	Users       UserRepository
	Calls       UsedCallsRepository
	Close       func(context.Context) error
}
