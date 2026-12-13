package ydb

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/oklog/ulid/v2"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/repo/ydb/logic"

	"github.com/ydb-platform/ydb-go-sdk/v3/table/types"
)

type EventRepository struct{ c *Client }
type TranscriptRepository struct{ c *Client }

func (r *TranscriptRepository) Save(ctx context.Context, t *entity.CallTranscript) error {
	if t == nil || t.CallID == "" {
		return fmt.Errorf("missing transcript call id")
	}
	return r.c.write(ctx, func(tx transaction) error {
		if err := tx.guard(t.UserID, t.StartedAt, t.CreatedAt); err != nil {
			return err
		}
		return tx.save("UPSERT", "call_transcripts", args{
			"user_id": types.Int64Value(t.UserID), "call_id": text(t.CallID), "booking_id": text(t.BookingID), "task_id": text(t.TaskID),
			"task_type": text(string(t.TaskType)), "transcript": jsonParam(t.Transcript), "end_reason": text(t.EndReason),
			"summary": text(t.Summary), "created_at": timestamp(t.CreatedAt), "started_at": timestamp(t.StartedAt),
		})
	})
}

// Restrict analytics to structural metadata. Never pass arbitrary input,
// transcript fragments, source references, or Telegram IDs through attrs.
func attributes(input map[string]any) []byte {
	allowed := map[string]any{}
	for k, v := range input {
		switch k {
		case "message_keys":
			var keys []string
			switch values := v.(type) {
			case []string:
				keys = values
			case []any:
				for _, raw := range values {
					if key, ok := raw.(string); ok {
						keys = append(keys, key)
					}
				}
			}
			var valid []string
			for _, key := range keys {
				if _, err := ulid.ParseStrict(key); err == nil {
					valid = append(valid, key)
				}
			}
			if len(valid) > 0 {
				allowed[k] = valid
			}
		case "len", "unique", "messages_in_task", "eligible_preferences", "call_id", "end_reason", "agreed", "refused", "status", "pref_id", "category", "version", "how", "facts", "bookings", "ms", "kind", "purpose", "attempts", "tokens", "messages", "error_code", "success", "model", "reason_code":
			switch v.(type) {
			case string, entity.PrefCategory, entity.TaskType, int, int32, int64, uint, uint32, uint64, float32, float64, bool:
				allowed[k] = v
			}
		}
	}
	b, err := json.Marshal(allowed)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func userKey(id int64) string { return fmt.Sprintf("u:%d", id) }

func eventRows(evs []entity.Event) types.Value {
	rows := make([]types.Value, 0, len(evs))
	for _, e := range evs {
		if e.ID == "" {
			e.ID = logic.ID()
		}
		if e.TS.IsZero() {
			e.TS = time.Now().UTC()
		}
		if e.StartedAt.IsZero() {
			e.StartedAt = e.TS
		}
		f := types.StructFieldValue
		rows = append(rows, types.StructValue(
			f("event_id", text(e.ID)), f("user_id", types.Int64Value(e.UserID)), f("user_key", text(userKey(e.UserID))),
			f("event_type", text(e.Type)), f("ts", timestamp(e.TS)), f("started_at", timestamp(e.StartedAt)),
			f("task_id", text(e.TaskID)), f("task_type", text(string(e.TaskType))), f("booking_id", text(e.BookingID)),
			f("attrs", types.JSONValueFromBytes(attributes(e.Attrs)))))
	}
	return types.ListValue(rows...)
}

// A retry after an ambiguous commit is idempotent by event_id. The join is in
// the same serializable transaction as the write, so even delayed flushes and
// retries cannot re-identify a user who has since cleared their memory.
func (r *EventRepository) WriteBatch(ctx context.Context, evs []entity.Event) error {
	for len(evs) > 0 {
		n := min(len(evs), 100)
		p := args{"rows": eventRows(evs[:n])}
		err := r.c.write(ctx, func(tx transaction) error {
			return tx.exec(`UPSERT INTO events (event_id,ts,user_key,event_type,task_id,task_type,booking_id,attrs)
    SELECT e.event_id,e.ts,e.user_key,e.event_type,e.task_id,e.task_type,e.booking_id,e.attrs
    FROM AS_TABLE($rows) AS e LEFT JOIN users AS u ON e.user_id=u.user_id
    WHERE u.memory_cleared_at IS NULL OR e.started_at > u.memory_cleared_at;`, p)
		})
		if err != nil {
			return err
		}
		evs = evs[n:]
	}
	return nil
}
