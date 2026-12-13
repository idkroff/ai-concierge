package ydb

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"tg_bot/internal/domain/repo"

	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"github.com/ydb-platform/ydb-go-sdk/v3/balancers"
	"github.com/ydb-platform/ydb-go-sdk/v3/table"
	yc "github.com/ydb-platform/ydb-go-yc"
)

type Store = repo.Store
type Client struct {
	db     *sdk.Driver
	prefix string
}

func New(ctx context.Context, dsn, auth string) (*Store, error) {
	c, err := NewClient(ctx, dsn, auth)
	if err != nil {
		return nil, err
	}
	if err = c.EnsureTables(ctx); err != nil {
		_ = c.Close(ctx)
		return nil, err
	}
	return c.store(), nil
}

func (c *Client) store() *Store {
	return &Store{Bookings: &BookingRepository{c}, Preferences: &PreferenceRepository{c},
		Events: &EventRepository{c}, Transcripts: &TranscriptRepository{c}, Eraser: &MemoryEraser{c},
		Users: NewUserRepository(c), Calls: NewUsedCallsRepository(c), Close: c.Close}
}

func options(dsn, auth string) ([]sdk.Option, error) {
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || len(u.Path) < 2 || strings.ContainsAny(u.Path, "`\"'\\;\n\r") || path.Clean(u.Path) != u.Path {
		return nil, errors.New("invalid YDB endpoint or database path")
	}
	if auth == "anonymous" {
		if u.Scheme != "grpc" {
			return nil, errors.New("anonymous mode is for local grpc:// only")
		}
		return []sdk.Option{sdk.WithAnonymousCredentials(), sdk.WithBalancer(balancers.SingleConn())}, nil
	}
	if u.Scheme != "grpcs" || auth == "" {
		return nil, errors.New("YDB needs grpcs:// and metadata or a service account file")
	}
	if auth == "metadata" {
		return []sdk.Option{yc.WithMetadataCredentials(), yc.WithInternalCA()}, nil
	}
	return []sdk.Option{yc.WithServiceAccountKeyFileCredentials(auth), yc.WithInternalCA()}, nil
}

func NewClient(ctx context.Context, dsn, auth string) (*Client, error) {
	opts, err := options(dsn, auth)
	if err != nil {
		return nil, err
	}
	db, err := sdk.Open(ctx, dsn, opts...)
	if err != nil {
		return nil, fmt.Errorf("open YDB: %w", err)
	}
	return &Client{db: db, prefix: db.Name()}, nil
}

func (c *Client) Close(ctx context.Context) error { return c.db.Close(ctx) }
func (c *Client) pragma() string                  { return "PRAGMA TablePathPrefix = \"" + c.prefix + "\";\n" }

// DDL comes exclusively from the static schema below. Keep migrations additive
// and prohibit multi-statement queries or absolute paths even in integration runs.
var additiveDDL = regexp.MustCompile(`(?i)^(CREATE TABLE [a-z_]+ *\(|ALTER TABLE [a-z_]+ (ADD COLUMN |SET \(TTL ))`)
var destructiveDDL = regexp.MustCompile(`(?i)\b(DROP|RENAME|TRUNCATE|REPLACE)\b`)

func safeDDL(sql string) bool {
	sql = strings.TrimSuffix(strings.TrimSpace(sql), ";")
	return additiveDDL.MatchString(sql) && !destructiveDDL.MatchString(sql) && !strings.ContainsAny(sql, ";/")
}
func (c *Client) applySchema(ctx context.Context, s table.Session, sql string) error {
	if !safeDDL(sql) {
		return errors.New("unsafe YDB schema change rejected")
	}
	return s.ExecuteSchemeQuery(ctx, c.pragma()+sql)
}
func (c *Client) ddl(ctx context.Context, sql string) error {
	return c.db.Table().Do(ctx, func(ctx context.Context, s table.Session) error { return c.applySchema(ctx, s, sql) })
}

// Migrating legacy users and counters is additive. Never drop or re-create a table.
var schema = []struct{ name, columns string }{
	{"users", "user_id Int64, name Utf8, phone Utf8, interactive_mode Bool, memory_cleared_at Timestamp, PRIMARY KEY(user_id)"},
	{"used_calls", "user_id Int64, count Uint32, drop_timestamp Timestamp, reservations Json, PRIMARY KEY(user_id)"},
	{"bookings", `user_id Int64, booking_id Utf8, restaurant_name Utf8, restaurant_norm Utf8, restaurant_phone Utf8, address Utf8, venue_type Utf8,
 starts_at Timestamp, starts_at_local Date, guests Uint32, user_name Utf8, preferences Json, status Utf8,
 last_call_id Utf8, created_at Timestamp, updated_at Timestamp, started_at Timestamp, deleted_at Timestamp, purge_at Timestamp,
 PRIMARY KEY(user_id,booking_id)`},
	{"booking_history", `user_id Int64, booking_id Utf8, entry_id Utf8, action Utf8, old_params Json, new_params Json, call_id Utf8,
 outcome Utf8, outcome_reason Utf8, created_at Timestamp, started_at Timestamp, deleted_at Timestamp, purge_at Timestamp,
 PRIMARY KEY(user_id,booking_id,entry_id)`},
	{"preferences", `user_id Int64, pref_id Utf8, fact_key Utf8, version Uint32, category Utf8, value Utf8,
 value_normalized Utf8, norm_key Utf8, embedding String, source_type Utf8, source_ref Utf8, source_quote Utf8,
 is_active Bool, replaced_by Utf8, created_at Timestamp, started_at Timestamp, deleted_at Timestamp, purge_at Timestamp,
 PRIMARY KEY(user_id,pref_id)`},
	{"call_transcripts", `user_id Int64, call_id Utf8, booking_id Utf8, task_id Utf8, task_type Utf8, transcript Json, end_reason Utf8,
 summary Utf8, created_at Timestamp, started_at Timestamp, deleted_at Timestamp, purge_at Timestamp, PRIMARY KEY(user_id,call_id)`},
	{"memory_tombstones", "user_id Int64, requested_at Timestamp, PRIMARY KEY(user_id)"},
	{"events", `event_id Utf8, ts Timestamp, user_key Utf8, event_type Utf8, task_id Utf8, task_type Utf8, booking_id Utf8,
 attrs Json, INDEX idx_events_user GLOBAL SYNC ON (user_key), PRIMARY KEY(event_id)`},
}

var privateTables = []string{"bookings", "booking_history", "preferences", "call_transcripts"}

func (c *Client) EnsureTables(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	dir, err := c.db.Scheme().ListDirectory(ctx, c.prefix)
	if err != nil {
		return fmt.Errorf("list schema: %w", err)
	}
	existing := map[string]bool{}
	for _, e := range dir.Children {
		existing[e.Name] = true
	}
	for _, t := range schema {
		if existing[t.name] {
			continue
		}
		if err := c.ddl(ctx, "CREATE TABLE "+t.name+" ("+t.columns+")"); err != nil {
			return fmt.Errorf("create %s: %w", t.name, err)
		}
	}
	for _, t := range schema {
		cols := map[string]string{}
		switch t.name {
		case "users":
			cols["interactive_mode"] = "Bool"
			cols["memory_cleared_at"] = "Timestamp"
		case "used_calls":
			cols["reservations"] = "Json"
		case "events", "memory_tombstones":
			continue
		default:
			if t.name == "bookings" {
				cols["address"] = "Utf8"
			}
			cols["started_at"] = "Timestamp"
			cols["deleted_at"] = "Timestamp"
			cols["purge_at"] = "Timestamp"
		}
		err := c.db.Table().Do(ctx, func(ctx context.Context, s table.Session) error {
			d, err := s.DescribeTable(ctx, path.Join(c.prefix, t.name))
			if err != nil {
				return err
			}
			for _, col := range d.Columns {
				delete(cols, col.Name)
			}
			for col, typ := range cols {
				if err := c.applySchema(ctx, s, "ALTER TABLE "+t.name+" ADD COLUMN "+col+" "+typ); err != nil {
					return err
				}
			}
			if _, ok := cols["purge_at"]; ok || strings.Contains(t.columns, "purge_at") && d.TimeToLiveSettings == nil {
				return c.applySchema(ctx, s, "ALTER TABLE "+t.name+` SET (TTL = Interval("PT0S") ON purge_at)`)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("migrate %s: %w", t.name, err)
		}
	}
	return nil
}
