package ydb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"testing"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/ydb/logic"

	"github.com/ydb-platform/ydb-go-sdk/v3/scheme"
	"github.com/ydb-platform/ydb-go-sdk/v3/table/result"
)

const testPrefix = "concierge_it_"

// The shared-database mode requires two explicit switches. Never adopt an
// existing directory or write to the root, even if a previous test failed.
func testDirectory(mode, requested string, appDSN bool, contents []scheme.Entry) (string, error) {
	switch mode {
	case "empty-database":
		if appDSN || requested != "" && requested != "new" {
			return "", errors.New("expected a dedicated empty test DB and new run")
		}
	case "isolated-directory":
		if requested != "new" && !runName.MatchString(requested) {
			return "", errors.New("set YDB_TEST_RUN=new or supply a fresh concierge_it_<32 hex> directory")
		}
	default:
		return "", errors.New("YDB_TEST_CONFIRM must explicitly select empty-database or isolated-directory")
	}
	if requested == "" || requested == "new" {
		requested = testPrefix + logic.ID()
	}
	for _, e := range contents {
		if e.Name == requested {
			return "", errors.New("test directory already exists")
		}
		if mode == "isolated-directory" || e.Name == ".sys" || e.Name == ".metadata" || e.IsDirectory() && runName.MatchString(e.Name) {
			continue
		}
		return "", errors.New("refusing to write to nonempty YDB root")
	}
	return requested, nil
}

func TestDirectoryIsolation(t *testing.T) {
	app := []scheme.Entry{{Name: "users", Type: scheme.EntryTable}}
	name := testPrefix + logic.ID()
	for _, tc := range []struct {
		mode, run string
		appDSN    bool
		children  []scheme.Entry
		allowed   bool
	}{
		{"", "", false, nil, false},
		{"empty-database", "", false, nil, true},
		{"empty-database", "", false, app, false},
		{"empty-database", "new", true, nil, false},
		{"isolated-directory", "", true, app, false},
		{"isolated-directory", "auto", true, app, false},
		{"isolated-directory", "../" + name, true, app, false},
		{"isolated-directory", "users", true, app, false},
		{"isolated-directory", name, true, []scheme.Entry{{Name: name, Type: scheme.EntryDirectory}}, false},
		{"isolated-directory", name, true, app, true},
		{"isolated-directory", "new", true, app, true},
	} {
		got, err := testDirectory(tc.mode, tc.run, tc.appDSN, tc.children)
		if (err == nil) != tc.allowed || tc.allowed && (!runName.MatchString(got) || path.Base(got) != got) {
			t.Errorf("mode %q run %q: unsafe directory decision", tc.mode, tc.run)
		}
	}
}

func TestYDBIntegration(t *testing.T) {
	dsn := os.Getenv("YDB_TEST_DSN")
	if dsn == "" {
		t.Skip("no YDB_TEST_DSN selected")
	}
	mode := os.Getenv("YDB_TEST_CONFIRM")
	run := os.Getenv("YDB_TEST_RUN")
	sameDB := dsn == os.Getenv("YDB_DSN")
	if _, err := testDirectory(mode, run, sameDB, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Minute)
	defer cancel()
	open := func() *Client {
		c, err := NewClient(ctx, dsn, os.Getenv("YDB_TEST_AUTH"))
		must(t, err)
		return c
	}
	c := open()
	defer func() { _ = c.Close(context.Background()) }()
	dir, err := c.db.Scheme().ListDirectory(ctx, c.prefix)
	must(t, err)
	testDir, err := testDirectory(mode, run, sameDB, dir.Children)
	must(t, err)
	c.prefix = path.Join(c.db.Name(), testDir)
	if !runName.MatchString(testDir) || path.Dir(c.prefix) != path.Clean(c.db.Name()) {
		t.Fatal("invalid integration directory")
	}
	t.Log("synthetic run in", testDir)
	must(t, c.db.Scheme().MakeDirectory(ctx, c.prefix))
	empty, err := c.db.Scheme().ListDirectory(ctx, c.prefix)
	must(t, err)
	if len(empty.Children) != 0 {
		t.Fatal("test directory not empty")
	}
	must(t, c.ddl(ctx, "CREATE TABLE users (user_id Int64,name Utf8,phone Utf8,PRIMARY KEY(user_id));"))
	must(t, c.ddl(ctx, "CREATE TABLE used_calls (user_id Int64,count Uint32,drop_timestamp Timestamp,PRIMARY KEY(user_id));"))
	must(t, c.write(ctx, func(tx transaction) error {
		return tx.exec("UPSERT INTO users(user_id,name) VALUES (10,'legacy'u); UPSERT INTO used_calls(user_id,count,drop_timestamp) VALUES (10,2u,$now);", args{"now": timestamp(time.Now())})
	}))
	must(t, c.EnsureTables(ctx))
	s := c.store()
	user, err := s.Users.Get(ctx, 10)
	must(t, err)
	if user.Name != "legacy" || user.InteractiveMode {
		t.Fatal("broken profile migration")
	}
	assertCount(t, s, 10, 2)
	contracts(t, s)
	if t.Failed() {
		return
	}
	t.Run("physical_purge", func(t *testing.T) {
		for _, name := range append(slices.Clone(privateTables), "memory_tombstones") {
			expected := uint64(0)
			if name == "bookings" || name == "booking_history" {
				expected = 1
			} // one fresh booking
			checkRows(t, c, name+" WHERE user_id = 1001", expected)
		}
		checkRows(t, c, "events WHERE user_key='u:1001'u", 0)
		checkRows(t, c, "events WHERE user_key='u:1002'u", 1)
		checkRows(t, c, "events WHERE user_key LIKE 'anon:%'u", 2)
	})
	if t.Failed() {
		return
	}
	const owner int64 = 2001
	now := time.Now().UTC().Truncate(time.Microsecond)
	for i := range 100 {
		b, h := exampleBooking(owner, fmt.Sprintf("b%03d", i), now.Add(time.Duration(i)*time.Minute))
		must(t, s.Bookings.Create(ctx, &b, &h))
		if i < 50 {
			p := exampleFact(owner, fmt.Sprintf("p%03d", i), now)
			p.Category = entity.Menu
			p.Embedding = make([]float32, 256)
			p.Embedding[i] = 1
			must(t, s.Preferences.AddVersion(ctx, &p, ""))
		}
	}
	checkRows(t, c, "preferences WHERE user_id=2001 AND created_at IS NOT NULL AND source_ref IS NOT NULL", 50)
	must(t, c.Close(ctx))
	c = open()
	c.prefix = path.Join(c.prefix, testDir)
	must(t, c.EnsureTables(ctx))
	s = c.store()
	expect(t, s.Transcripts.Save(ctx, &entity.CallTranscript{UserID: 1001, CallID: "delayed", StartedAt: now.Add(-time.Hour), CreatedAt: now}), repo.ErrMemoryCleared)
	search := func() {
		rows, err := s.Bookings.ListForMatching(ctx, owner)
		must(t, err)
		prefs, err := s.Preferences.ListActive(ctx, owner)
		must(t, err)
		if len(rows) != 100 || len(prefs) != 50 {
			t.Fatalf("restart: %d bookings, %d facts", len(rows), len(prefs))
		}
	}
	search()
	t.Log("TC-32: 100 bookings and 50 facts after closing and reopening the driver")
	var samples []time.Duration
	for range 100 {
		start := time.Now()
		search()
		samples = append(samples, time.Since(start))
	}
	slices.Sort(samples)
	t.Logf("TC-37: 100 searches, p50=%v p95=%v max=%v", samples[49], samples[94], samples[99])
	if samples[94] > 500*time.Millisecond {
		t.Error("TC-37 p95 exceeds 500 ms")
	}
}

func checkRows(t *testing.T, c *Client, expr string, want uint64) {
	t.Helper()
	n, err := read(t.Context(), c, "SELECT COUNT(*) FROM "+expr+";", nil, func(r result.Result) (uint64, error) {
		var value uint64
		err := r.ScanWithDefaults(&value)
		return value, err
	})
	if err != nil {
		t.Fatal("failed to read test row count")
	}
	if len(n) != 1 || n[0] != want {
		t.Fatalf("%s: count %v, want %d", expr, n, want)
	}
}
