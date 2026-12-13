package ydb

import (
	"context"
	"errors"
	"strings"
	"time"

	"tg_bot/internal/repo/ydb/logic"

	"github.com/ydb-platform/ydb-go-sdk/v3/table/result"
)

type MemoryEraser struct{ c *Client }

// The high-water mark lives on the retained registration, separate from the
// transient purge queue. It survives restarts and does not contain the anon key.
func (r *MemoryEraser) EraseUser(ctx context.Context, id int64) error {
	return r.c.write(ctx, func(tx transaction) error {
		p := uid(id)
		var counts []uint64
		err := tx.run(`SELECT COUNT(*) FROM preferences WHERE user_id=$user_id AND is_active AND deleted_at IS NULL;
          SELECT COUNT(*) FROM bookings WHERE user_id=$user_id AND deleted_at IS NULL;`, p, func(res result.Result) error {
			var n uint64
			if err := res.ScanWithDefaults(&n); err != nil {
				return err
			}
			counts = append(counts, n)
			return nil
		})
		if err != nil {
			return err
		}
		if len(counts) != 2 {
			return errors.New("incomplete pre-erase counts")
		}
		now := time.Now().UTC()
		p["cutoff"] = timestamp(now)
		p["anon"] = text("anon:" + logic.ID())
		p["uk"] = text(userKey(id))
		p["event_id"] = text(logic.ID())
		p["attrs"] = jsonParam(map[string]uint64{"facts": counts[0], "bookings": counts[1]})
		var q strings.Builder
		for _, name := range privateTables {
			q.WriteString("UPDATE " + name + " SET deleted_at=$cutoff,purge_at=$cutoff WHERE user_id=$user_id AND deleted_at IS NULL;\n")
		}
		q.WriteString(`UPSERT INTO users (user_id,memory_cleared_at) VALUES ($user_id,$cutoff);
   UPSERT INTO memory_tombstones (user_id,requested_at) VALUES ($user_id,$cutoff);
   UPDATE events ON SELECT event_id,$anon AS user_key FROM events VIEW idx_events_user WHERE user_key=$uk;
   INSERT INTO events (event_id,ts,user_key,event_type,attrs) VALUES ($event_id,$cutoff,$anon,'memory_cleared'u,$attrs);`)
		return tx.exec(q.String(), p)
	})
}

// A fresh booking created after deletion must survive the next sweep. A
// repeated /forget updates the tombstone and conflicts with a concurrent sweep.
func (r *MemoryEraser) Purge(ctx context.Context) (int, error) {
	total := 0
	for {
		ids, err := read(ctx, r.c, "SELECT user_id FROM memory_tombstones LIMIT 100;", nil, func(res result.Result) (int64, error) {
			var id int64
			err := res.ScanWithDefaults(&id)
			return id, err
		})
		if err != nil {
			return total, err
		}
		for _, id := range ids {
			err = r.c.write(ctx, func(tx transaction) error {
				var q strings.Builder
				for _, name := range privateTables {
					q.WriteString("DELETE FROM " + name + " WHERE user_id=$user_id AND deleted_at IS NOT NULL;\n")
				}
				q.WriteString("DELETE FROM memory_tombstones WHERE user_id=$user_id;")
				return tx.exec(q.String(), uid(id))
			})
			if err != nil {
				return total, err
			}
			total++
		}
		if len(ids) < 100 {
			return total, nil
		}
	}
}
