package repo

import (
	"context"
	"errors"
)

type UsedCallsRepository interface {
	EnsureAtLeast(ctx context.Context, userID int64, floor uint32) error
	GetTodayCount(ctx context.Context, userID int64) (uint32, error)
	Reserve(ctx context.Context, userID int64, limit uint32) (token string, err error)
	Release(ctx context.Context, userID int64, token string) error
	Increment(ctx context.Context, userID int64) error
	Reset(ctx context.Context, userID int64) error
}

// ErrStartUnknown means the request was sent but its acknowledgement was lost.
var ErrStartUnknown = errors.New("call startup status unknown")
