package ydb

import (
	"context"
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb"
	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"github.com/ydb-platform/ydb-go-sdk/v3/balancers"
	"github.com/ydb-platform/ydb-go-sdk/v3/retry/budget"
	"github.com/ydb-platform/ydb-go-sdk/v3/table"
	"github.com/ydb-platform/ydb-go-sdk/v3/table/result"
	yc "github.com/ydb-platform/ydb-go-yc"
	"google.golang.org/grpc/codes"
)

var runName = regexp.MustCompile("^" + testPrefix + "[0-9a-f]{32}$")

func previousRun(t *testing.T, ctx context.Context, dsn string) *Client {
	t.Helper()
	if dsn == "" || os.Getenv("YDB_TEST_RUN") == "" {
		t.Skip("no previous run selected")
	}
	c, err := NewClient(ctx, dsn, os.Getenv("YDB_TEST_AUTH"))
	if err != nil {
		t.Fatal("unable to open test YDB for positive control")
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	name := os.Getenv("YDB_TEST_RUN")
	if name == "auto" {
		dir, err := c.db.Scheme().ListDirectory(ctx, c.prefix)
		if err != nil {
			t.Fatal("cannot list test database")
		}
		var matches []string
		for _, e := range dir.Children {
			if e.IsDirectory() && runName.MatchString(e.Name) {
				matches = append(matches, e.Name)
			}
		}
		if len(matches) != 1 {
			t.Fatal("set YDB_TEST_RUN to exactly one test directory")
		}
		name = matches[0]
	}
	if !runName.MatchString(name) {
		t.Fatal("invalid test directory name")
	}
	t.Log("synthetic run in", name)
	c.prefix = path.Join(c.prefix, name)
	return c
}

// Use SELECT only, including when a previous run pre-dates newer columns.
// The original fixture intentionally wrote one new booking after /forget.
func TestYDBReadback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	c := previousRun(t, ctx, os.Getenv("YDB_TEST_DSN"))
	for _, q := range []struct {
		expr  string
		count uint64
	}{
		{"bookings WHERE user_id=2001 AND status='confirmed'u AND deleted_at IS NULL", 100},
		{"booking_history WHERE user_id=2001 AND deleted_at IS NULL", 100},
		{"preferences WHERE user_id=2001 AND is_active AND embedding IS NOT NULL AND deleted_at IS NULL", 50},
		{"preferences WHERE user_id=1002 AND is_active AND deleted_at IS NULL", 1},
		{"bookings WHERE user_id=1001 AND booking_id='fresh'u AND deleted_at IS NULL", 1},
	} {
		checkRows(t, c, q.expr, q.count)
	}
	t.Log("TC-32: fresh process verified 100 bookings with history, 50 active facts with vectors and isolated post-erase data")
	dates, err := read(ctx, c, "SELECT memory_cleared_at FROM users WHERE user_id=1001;", nil, func(res result.Result) (time.Time, error) {
		var at time.Time
		err := res.ScanWithDefaults(&at)
		return at, err
	})
	if err != nil {
		t.Fatal("failed to read erase watermark")
	}
	if len(dates) != 1 || dates[0].IsZero() {
		t.Fatal("missing erase watermark")
	}
	age := time.Since(dates[0])
	verify := func(t *testing.T) {
		for _, q := range []string{
			"bookings WHERE user_id=1001 AND booking_id!='fresh'u",
			"booking_history WHERE user_id=1001 AND booking_id!='fresh'u",
			"preferences WHERE user_id=1001", "call_transcripts WHERE user_id=1001",
			"memory_tombstones WHERE user_id=1001", "events WHERE user_key='u:1001'u",
		} {
			checkRows(t, c, q, 0)
		}
		checkRows(t, c, "events WHERE user_key LIKE 'anon:%'u", 2)
		t.Logf("TC-27: physical removal verified %s after erase", age.Round(time.Second))
	}
	t.Run("physical_removal_now", verify)
	t.Run("after_24h", func(t *testing.T) {
		if age < 24*time.Hour {
			t.Skipf("24 h not elapsed, repeat at or after %s", dates[0].Add(24*time.Hour).UTC().Format(time.RFC3339Nano))
		}
		verify(t)
	})
}

// A valid operator identity is supplied externally. Do not equate an
// unauthenticated token, missing schema, or timeout with denied read access.
func explicitDenial(msg string) bool {
	normalized := strings.NewReplacer(" ", "", "_", "", "-", "").Replace(strings.ToLower(msg))
	return strings.Contains(normalized, "accessdenied") || strings.Contains(normalized, "permissiondenied") || strings.Contains(normalized, "accessisdenied")
}

func denied(t *testing.T, err error) bool {
	if err == nil || sdk.IsTimeoutError(err) || sdk.IsTransportError(err, codes.Unauthenticated) {
		return false
	}
	if sdk.IsOperationError(err, Ydb.StatusIds_UNAUTHORIZED) || sdk.IsTransportError(err, codes.PermissionDenied) {
		return true
	}
	if !sdk.IsOperationError(err, Ydb.StatusIds_ABORTED, Ydb.StatusIds_SCHEME_ERROR) {
		return false
	}
	// A top-level ABORTED (or an unresolved path) alone is inconclusive.
	// Inspect the structured nested server issues. Do not log the message,
	// which can contain the endpoint, account and database path.
	accessDenied := false
	sdk.IterateByIssues(err, func(msg string, code Ydb.StatusIds_StatusCode, _ uint32) {
		denial := explicitDenial(msg)
		t.Logf("YDB issue code=%d explicit_access_denied=%t", code, denial)
		accessDenied = accessDenied || denial
	})
	return accessDenied
}

func TestYDBOperatorDenied(t *testing.T) {
	token := os.Getenv("YDB_OPERATOR_IAM_TOKEN")
	if token == "" {
		t.Skip("no short-lived operator credential")
	}
	dsn := os.Getenv("YDB_TEST_DSN")
	if !strings.HasPrefix(dsn, "grpcs://") || os.Getenv("YDB_TEST_RUN") == "" {
		t.Fatal("require a TLS test DSN and a previous run")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	control := previousRun(t, ctx, dsn)
	// A single endpoint avoids needing discovery privileges for this check.
	noRetries := budget.Limited(0)
	defer noRetries.Stop()
	db, err := sdk.Open(ctx, dsn, sdk.WithRetryBudget(noRetries), sdk.WithAccessTokenCredentials(token), yc.WithInternalCA(), sdk.WithBalancer(balancers.SingleConn()))
	if err != nil {
		t.Fatal("operator driver did not open, SELECT not verified")
	}
	defer db.Close(context.Background())
	operator := &Client{db: db, prefix: control.prefix}
	// Verify that the operator can create a session and execute a constant query.
	ok, err := read(ctx, operator, "SELECT 1;", nil, func(r result.Result) (int32, error) { var v int32; err := r.ScanWithDefaults(&v); return v, err })
	if err != nil || len(ok) != 1 || ok[0] != 1 {
		t.Fatal("operator SELECT 1 failed, authorization check inconclusive")
	}
	t.Log("TC-38: operator SELECT 1 passed")
	for _, name := range privateTables {
		t.Run(name, func(t *testing.T) {
			// A proper read attempt with no value logged, even on unexpected success.
			sql := fmt.Sprintf("SELECT user_id FROM %s WHERE user_id=2001 LIMIT 1;", name)
			scan := func(r result.Result) (int64, error) { var id int64; err := r.ScanWithDefaults(&id); return id, err }
			rows, err := read(ctx, control, sql, nil, scan)
			if err != nil || len(rows) == 0 && name != "call_transcripts" {
				t.Fatal("positive control failed")
			}
			// A retryable ABORTED can contain a more specific nested issue.
			// Preserve the first server response instead of timing out during retries.
			var firstError error
			invoked := false
			err = operator.db.Table().Do(ctx, func(ctx context.Context, s table.Session) error {
				invoked = true
				tx := transaction{ctx: ctx, c: operator, session: s}
				firstError = tx.run(sql, nil, func(r result.Result) error { _, err := scan(r); return err })
				return nil
			})
			if invoked {
				err = firstError
			}
			if err != nil {
				t.Logf("SELECT invoked=%t", invoked)

			}
			if err == nil {
				t.Fatal("operator was allowed to read")
			}
			if !invoked || !denied(t, err) {
				if e := sdk.OperationError(err); e != nil {
					t.Fatalf("inconclusive SELECT, YDB status %s", e.Name())
				}
				if e := sdk.TransportError(err); e != nil {
					t.Fatalf("inconclusive SELECT, transport status %s", e.Name())
				}
				t.Fatal("inconclusive SELECT, no permission-denied status")
			}
			t.Log("TC-38: authorized control passed, operator denied")
		})
	}
}
