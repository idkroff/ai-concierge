package ydb

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"tg_bot/internal/domain/repo"

	"github.com/ydb-platform/ydb-go-sdk/v3/table"
	"github.com/ydb-platform/ydb-go-sdk/v3/table/result"
	"github.com/ydb-platform/ydb-go-sdk/v3/table/types"
)

type args map[string]types.Value

func uid(id int64) args         { return args{"user_id": types.Int64Value(id)} }
func text(v string) types.Value { return types.TextValue(v) }
func timestamp(t time.Time) types.Value {
	if t.IsZero() {
		return types.NullValue(types.TypeTimestamp)
	}
	return types.TimestampValueFromTime(t.UTC())
}

func jsonParam(v any) types.Value {
	// Used only for typed rows containing strings, counters and timestamps.
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return types.JSONValueFromBytes(b)
}

// Only static SQL and application-owned parameter names go into the query text.
func (p args) compile(sql string) (string, *table.QueryParameters, error) {
	var q strings.Builder
	vars := make([]table.ParameterOption, 0, len(p))
	for _, key := range slices.Sorted(maps.Keys(p)) {
		v := p[key]
		if v == nil {
			return "", nil, fmt.Errorf("cannot encode parameter %s", key)
		}
		fmt.Fprintf(&q, "DECLARE $%s AS %s;\n", key, v.Type().Yql())
		vars = append(vars, table.ValueParam("$"+key, v))
	}
	return q.String() + sql, table.NewQueryParameters(vars...), nil
}

type transaction struct {
	ctx     context.Context
	c       *Client
	actor   table.TransactionActor
	session table.Session
}

func (c *Client) write(ctx context.Context, f func(transaction) error) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return c.db.Table().DoTx(ctx, func(ctx context.Context, tx table.TransactionActor) error {
		return f(transaction{ctx: ctx, c: c, actor: tx})
	})
}

func (tx transaction) run(sql string, p args, scan func(result.Result) error) error {
	q, params, err := p.compile(sql)
	if err != nil {
		return err
	}
	var res result.Result
	if tx.actor != nil {
		res, err = tx.actor.Execute(tx.ctx, tx.c.pragma()+q, params)
	} else {
		_, res, err = tx.session.Execute(tx.ctx, table.DefaultTxControl(), tx.c.pragma()+q, params)
	}
	if err != nil {
		return err
	}
	defer res.Close()
	for res.NextResultSet(tx.ctx) {
		if res.CurrentResultSet().Truncated() {
			return fmt.Errorf("truncated YDB result")
		}
		for res.NextRow() {
			if scan != nil {
				if err := scan(res); err != nil {
					return err
				}
			}
		}
	}
	return res.Err()
}

func (tx transaction) exec(sql string, p args) error { return tx.run(sql, p, nil) }
func (tx transaction) save(verb, name string, p args) error {
	cols := slices.Sorted(maps.Keys(p))
	return tx.exec(verb+" INTO "+name+" (`"+strings.Join(cols, "`,`")+"`) VALUES ($"+strings.Join(cols, ",$")+");", p)
}

func read[T any](ctx context.Context, c *Client, sql string, p args, scan func(result.Result) (T, error)) ([]T, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var rows []T
	err := c.db.Table().Do(ctx, func(ctx context.Context, s table.Session) error {
		rows = nil
		tx := transaction{ctx: ctx, c: c, session: s}
		return tx.run(sql, p, func(res result.Result) error {
			v, err := scan(res)
			if err != nil {
				return err
			}
			rows = append(rows, v)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func first[T any](rows []T, err, missing error) (*T, error) {
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, missing
	}
	return &rows[0], nil
}

func (tx transaction) guard(id int64, started, created time.Time) error {
	if started.IsZero() {
		started = created
	}
	return tx.run("SELECT memory_cleared_at FROM users WHERE user_id = $user_id;", uid(id), func(res result.Result) error {
		var cutoff time.Time
		if err := res.ScanWithDefaults(&cutoff); err != nil {
			return err
		}
		if !cutoff.IsZero() && started.UnixMicro() <= cutoff.UnixMicro() {
			return repo.ErrMemoryCleared
		}
		return nil
	})
}
