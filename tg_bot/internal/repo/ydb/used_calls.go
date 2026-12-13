package ydb

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/ydb-platform/ydb-go-sdk/v3/table/result"
	"github.com/ydb-platform/ydb-go-sdk/v3/table/types"
	"tg_bot/internal/repo/ydb/logic"
)

type UsedCallsRepository struct{ c *Client }

func NewUsedCallsRepository(c *Client) *UsedCallsRepository { return &UsedCallsRepository{c} }

const getQuota = "SELECT `count`,drop_timestamp,reservations FROM used_calls WHERE user_id = $user_id;"

func quotaRow(r result.Result) (q logic.Quota, err error) {
	var tokens []byte
	err = r.ScanWithDefaults(&q.Count, &q.Date, &tokens)
	if err == nil && len(tokens) > 0 {
		err = json.Unmarshal(tokens, &q.Tokens)
	}
	return q, err
}

func (r *UsedCallsRepository) GetTodayCount(ctx context.Context, id int64) (uint32, error) {
	rows, err := read(ctx, r.c, getQuota, uid(id), quotaRow)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	return rows[0].Today(time.Now()).Count, nil
}

func (r *UsedCallsRepository) change(ctx context.Context, id int64, fn func(*logic.Quota) bool) error {
	return r.c.write(ctx, func(tx transaction) error {
		var q logic.Quota
		if err := tx.run(getQuota, uid(id), func(res result.Result) error {
			var err error
			q, err = quotaRow(res)
			return err
		}); err != nil {
			return err
		}
		q = q.Today(time.Now())
		if !fn(&q) {
			return nil
		}
		p := uid(id)
		p["count"] = types.Uint32Value(q.Count)
		p["drop_timestamp"] = timestamp(q.Date)
		p["reservations"] = jsonParam(q.Tokens)
		return tx.save("UPSERT", "used_calls", p)
	})
}

func (r *UsedCallsRepository) Reserve(ctx context.Context, id int64, limit uint32) (string, error) {
	token := logic.ID()
	ok, err := r.ReserveToken(ctx, id, limit, token)
	if err != nil || !ok {
		return "", err
	}
	return token, nil
}

// ReserveToken lets the caller compensate an ambiguous result with Release
// using a token that was known before the database request was sent.
func (r *UsedCallsRepository) ReserveToken(ctx context.Context, id int64, limit uint32, token string) (bool, error) {
	if err := logic.CheckToken(token); err != nil {
		return false, err
	}
	var accepted bool
	err := r.change(ctx, id, func(q *logic.Quota) bool {
		before := q.Count
		accepted = q.Reserve(limit, token)
		return q.Count != before
	})
	return accepted && err == nil, err
}

func (r *UsedCallsRepository) Release(ctx context.Context, id int64, token string) error {
	return r.change(ctx, id, func(q *logic.Quota) bool { return q.Release(token) })
}

func (r *UsedCallsRepository) Increment(ctx context.Context, id int64) error {
	return r.change(ctx, id, func(q *logic.Quota) bool { return q.Reserve(math.MaxUint32, "") })
}

func (r *UsedCallsRepository) Reset(ctx context.Context, id int64) error {
	return r.change(ctx, id, func(q *logic.Quota) bool { *q = logic.Quota{Date: time.Now()}; return true })
}

// EnsureAtLeast reconciles the single bot's durable emergency journal. A retry
// cannot double-count calls or reduce a higher concurrently observed count.
func (r *UsedCallsRepository) EnsureAtLeast(ctx context.Context, id int64, floor uint32) error {
	return r.change(ctx, id, func(q *logic.Quota) bool {
		if q.Count >= floor {
			return false
		}
		q.Count = floor
		return true
	})
}
