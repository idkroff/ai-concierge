//go:build pilot

package ydb

import (
	"context"
	"errors"
	"net/url"
	"strings"

	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	yc "github.com/ydb-platform/ydb-go-yc"
)

// OpenPilotStore is for an isolated test driver without a VM metadata identity.
// Use an existing schema and never run migrations with this credential.
func OpenPilotStore(ctx context.Context, dsn, token string) (*Store, error) {
	u, e := url.Parse(dsn)
	if e != nil || u.Host != "ydb.serverless.yandexcloud.net:2135" || !strings.HasPrefix(u.Path, "/ru-central1/") || token == "" {
		return nil, errors.New("invalid test endpoint")
	}
	if _, err := options(dsn, "metadata"); err != nil {
		return nil, err
	}
	db, err := sdk.Open(ctx, dsn, sdk.WithAccessTokenCredentials(token), yc.WithInternalCA())
	if err != nil {
		return nil, err
	}
	c := &Client{db: db, prefix: db.Name()}
	return c.store(), nil
}
