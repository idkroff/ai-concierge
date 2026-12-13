package ydb

import (
	"context"
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"

	"github.com/ydb-platform/ydb-go-sdk/v3/table/result"
	"github.com/ydb-platform/ydb-go-sdk/v3/table/types"
)

type UserRepository struct{ c *Client }

func NewUserRepository(c *Client) *UserRepository { return &UserRepository{c} }
func (r *UserRepository) Get(ctx context.Context, id int64) (entity.User, error) {
	rows, err := read(ctx, r.c, "SELECT name,phone,interactive_mode FROM users WHERE user_id=$user_id AND name IS NOT NULL;", uid(id),
		func(res result.Result) (entity.User, error) {
			u := entity.User{UserID: id}
			err := res.ScanWithDefaults(&u.Name, &u.Phone, &u.InteractiveMode)
			return u, err
		})
	if err != nil {
		return entity.User{}, err
	}
	if len(rows) == 0 {
		return entity.User{}, repo.ErrUserNotFound
	}
	return rows[0], nil
}

func (r *UserRepository) Save(ctx context.Context, u entity.User) error {
	p := uid(u.UserID)
	p["name"] = text(u.Name)
	p["phone"] = text(u.Phone)
	p["interactive_mode"] = types.BoolValue(u.InteractiveMode)
	return r.c.write(ctx, func(tx transaction) error { return tx.save("UPSERT", "users", p) })
}
