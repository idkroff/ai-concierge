package usecase

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/oklog/ulid/v2"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
)

type EventLogger interface{ Log(entity.Event) }
type queueItem struct {
	ev      entity.Event
	barrier chan error
}

type Events struct {
	queue chan queueItem
	done  chan struct{}
}

func StartEvents(ctx context.Context, r repo.EventRepository) *Events {
	e := &Events{make(chan queueItem, 10000), make(chan struct{})}
	go e.run(ctx, r)
	return e
}

func (e *Events) Wait() { <-e.done }
func (e *Events) Log(ev entity.Event) {
	if e == nil {
		return
	}
	if ev.ID == "" {
		ev.ID = ulid.Make().String()
	}
	if ev.TS.IsZero() {
		ev.TS = time.Now().UTC()
	}
	if ev.StartedAt.IsZero() {
		ev.StartedAt = ev.TS
	}
	select {
	case e.queue <- queueItem{ev: ev}:
	default:
		log.Println("events: queue full, dropped event")
	}
}

func (e *Events) Flush(ctx context.Context) error {
	ch := make(chan error, 1)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.done:
		return context.Canceled
	case e.queue <- queueItem{barrier: ch}:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.done:
		return context.Canceled
	case err := <-ch:
		return err
	}
}

func (e *Events) run(ctx context.Context, r repo.EventRepository) {
	defer close(e.done)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	batch := make([]entity.Event, 0, 50)
	flush := func() bool {
		if len(batch) == 0 {
			return true
		}
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := r.WriteBatch(c, batch); err != nil {
			log.Println("events: write failed")
			return false
		}
		batch = make([]entity.Event, 0, 50)
		return true
	}
	for {
		if len(batch) == 50 {
			if !flush() {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					continue
				}
			}
		}
		select {
		case ev := <-e.queue:
			if ev.barrier != nil {
				if flush() {
					ev.barrier <- nil
				} else {
					ev.barrier <- errors.New("flush failed")
				}
			} else {
				batch = append(batch, ev.ev)
			}
		case <-tick.C:
			flush()
		case <-ctx.Done():
			for len(e.queue) > 0 && len(batch) < 10000 {
				if item := <-e.queue; item.barrier == nil {
					batch = append(batch, item.ev)
				}
			}
			flush()
			return
		}
	}
}

func StartPurge(ctx context.Context, eraser repo.MemoryEraser) {
	go func() {
		tick := time.NewTicker(6 * time.Hour)
		defer tick.Stop()
		for {
			c, cancel := context.WithTimeout(ctx, 2*time.Minute)
			_, err := eraser.Purge(c)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Println("memory: purge failed")
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}
