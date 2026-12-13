// Package memorytest provides an isolated in-process repository for offline
// behavioral tests. It is never a fallback for an unavailable database.
package memorytest

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/ydb/logic"
)

type registry struct {
	mu            sync.Mutex
	users         map[int64]*profile
	events        []entity.Event
	nextAnonymous int64
}

type profile struct {
	user        *entity.User
	calls       logic.Quota
	cutoff      time.Time
	bookings    map[string]entity.Booking
	history     map[string][]entity.BookingChange
	facts       map[string]entity.Preference
	transcripts map[string]entity.CallTranscript
}

type users struct{ *registry }
type calls struct{ *registry }
type bookings struct{ *registry }
type preferences struct{ *registry }

func New() *repo.Store {
	r := &registry{users: make(map[int64]*profile)}
	return &repo.Store{Users: users{r}, Calls: calls{r}, Bookings: bookings{r}, Preferences: preferences{r},
		Eraser: r, Transcripts: r, Events: r, Close: func(context.Context) error { return nil }}
}

func (r *registry) profile(id int64) *profile {
	p := r.users[id]
	if p == nil {
		p = &profile{bookings: map[string]entity.Booking{}, history: map[string][]entity.BookingChange{}, facts: map[string]entity.Preference{}, transcripts: map[string]entity.CallTranscript{}}
		r.users[id] = p
	}
	return p
}

func (p *profile) stale(start, created time.Time) bool {
	if start.IsZero() {
		start = created
	}
	return !p.cutoff.IsZero() && !start.After(p.cutoff)
}

func (r users) Get(ctx context.Context, id int64) (entity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if u := r.profile(id).user; u != nil {
		return *u, nil
	}
	return entity.User{}, repo.ErrUserNotFound
}

func (r users) Save(ctx context.Context, u entity.User) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.profile(u.UserID).user = &u
	return nil
}

func (r calls) GetTodayCount(ctx context.Context, id int64) (uint32, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.profile(id).calls.Today(time.Now()).Count, nil
}

func (r calls) Reserve(ctx context.Context, id int64, limit uint32) (string, error) {
	token := logic.ID()
	ok, err := r.ReserveToken(ctx, id, limit, token)
	if err != nil || !ok {
		return "", err
	}
	return token, nil
}

func (r calls) ReserveToken(ctx context.Context, id int64, limit uint32, token string) (bool, error) {
	if err := logic.CheckToken(token); err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	q := &r.profile(id).calls
	*q = q.Today(time.Now())
	return q.Reserve(limit, token), nil
}

func (r calls) Release(ctx context.Context, id int64, token string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := &r.profile(id).calls
	*q = q.Today(time.Now())
	q.Release(token)
	return nil
}

func (r calls) Increment(ctx context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := &r.profile(id).calls
	*q = q.Today(time.Now())
	q.Reserve(math.MaxUint32, "")
	return nil
}

func (r calls) Reset(ctx context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.profile(id).calls = logic.Quota{Date: time.Now()}
	return nil
}

func (r *registry) EraseUser(ctx context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.profile(id)
	delete(r.users, id)
	next := r.profile(id)
	next.cutoff, next.user, next.calls = time.Now(), p.user, p.calls
	r.nextAnonymous--
	for i := range r.events {
		if r.events[i].UserID == id {
			r.events[i].UserID = r.nextAnonymous
		}
	}
	r.events = append(r.events, entity.Event{UserID: r.nextAnonymous, TS: next.cutoff, Type: "memory_cleared", ID: logic.ID()})
	return nil
}

func (r *registry) Purge(context.Context) (int, error) { return 0, nil }
func (r *registry) Save(ctx context.Context, t *entity.CallTranscript) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.profile(t.UserID)
	if p.stale(t.StartedAt, t.CreatedAt) {
		return repo.ErrMemoryCleared
	}
	v := *t
	v.Transcript = slices.Clone(t.Transcript)
	p.transcripts[t.CallID] = v
	return nil
}

func (r *registry) WriteBatch(ctx context.Context, events []entity.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range events {
		if !r.profile(e.UserID).stale(e.StartedAt, e.TS) {
			r.events = append(r.events, e)
		}
	}
	return nil
}

func Events(s *repo.Store) []entity.Event {
	r := s.Events.(*registry)
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func Transcripts(s *repo.Store, id int64) []entity.CallTranscript {
	r := s.Transcripts.(*registry)
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []entity.CallTranscript
	for _, tr := range r.profile(id).transcripts {
		tr.Transcript = slices.Clone(tr.Transcript)
		out = append(out, tr)
	}
	return out
}

func (r calls) EnsureAtLeast(ctx context.Context, id int64, floor uint32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := &r.profile(id).calls
	*q = q.Today(time.Now())
	q.Count = max(q.Count, floor)
	return nil
}
