//go:build pilot

package bot

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"github.com/ydb-platform/ydb-go-sdk/v3/table"
	"github.com/ydb-platform/ydb-go-sdk/v3/table/types"
	yc "github.com/ydb-platform/ydb-go-yc"
	tele "gopkg.in/telebot.v3"

	"tg_bot/config"
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/ydb"
	"tg_bot/internal/repo/ydb/logic"
)

// TC-27. Only the initial run can write. Rechecks require BOTH logged
// identifiers, use SELECT only and never start a handler or a cleanup job.
// The test does not write an event-to-user lookup into the retained profile.
type erasureRun struct {
	uid   int64
	event string
}

func (r erasureRun) valid() bool {
	return r.uid > 1<<52 && r.uid < 1<<53 && regexp.MustCompile("^[0-9a-f]{32}$").MatchString(r.event)
}

type erasureCounts struct {
	rows, deleted, due                    [4]uint64
	profiles, quotas, pending, identified uint64
	cleared                               time.Time
	key, kind                             string
}

// Count physically present rows, including those hidden from normal reads.
// A new profile must have no previous rows, queued work, usage or event ID.
func (r erasureRun) snapshot(t *testing.T, db *sdk.Driver) erasureCounts {
	t.Helper()
	if !r.valid() {
		t.Fatal("invalid synthetic run")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	var c erasureCounts
	err := db.Table().Do(ctx, func(ctx context.Context, s table.Session) error {
		c = erasureCounts{}
		_, res, err := s.Execute(ctx, table.DefaultTxControl(), `
DECLARE $uid AS Int64;
DECLARE $uk AS Utf8;
DECLARE $event AS Utf8;
SELECT COUNT(*),COUNT(deleted_at),COUNT(purge_at) FROM bookings WHERE user_id=$uid;
SELECT COUNT(*),COUNT(deleted_at),COUNT(purge_at) FROM booking_history WHERE user_id=$uid;
SELECT COUNT(*),COUNT(deleted_at),COUNT(purge_at) FROM preferences WHERE user_id=$uid;
SELECT COUNT(*),COUNT(deleted_at),COUNT(purge_at) FROM call_transcripts WHERE user_id=$uid;
SELECT COUNT(*) FROM users WHERE user_id=$uid;
SELECT COUNT(*) FROM used_calls WHERE user_id=$uid;
SELECT COUNT(*) FROM memory_tombstones WHERE user_id=$uid;
SELECT COUNT(*) FROM events VIEW idx_events_user WHERE user_key=$uk;
SELECT memory_cleared_at FROM users WHERE user_id=$uid;
SELECT user_key,event_type FROM events WHERE event_id=$event;
`, table.NewQueryParameters(
			table.ValueParam("$uid", types.Int64Value(r.uid)),
			table.ValueParam("$uk", types.TextValue(fmt.Sprintf("u:%d", r.uid))),
			table.ValueParam("$event", types.TextValue(r.event)),
		))
		if err != nil {
			return err
		}
		defer res.Close()
		missing := errors.New("incomplete erasure evidence query")
		for i := range c.rows {
			if !res.NextResultSet(ctx) || !res.NextRow() {
				return missing
			}
			if err = res.ScanWithDefaults(&c.rows[i], &c.deleted[i], &c.due[i]); err != nil {
				return err
			}
		}
		for _, n := range []*uint64{&c.profiles, &c.quotas, &c.pending, &c.identified} {
			if !res.NextResultSet(ctx) || !res.NextRow() {
				return missing
			}
			if err = res.ScanWithDefaults(n); err != nil {
				return err
			}
		}
		if !res.NextResultSet(ctx) {
			return missing
		}
		if res.NextRow() {
			if err = res.ScanWithDefaults(&c.cleared); err != nil {
				return err
			}
		}
		if !res.NextResultSet(ctx) {
			return missing
		}
		if res.NextRow() {
			if err = res.ScanWithDefaults(&c.key, &c.kind); err != nil {
				return err
			}
		}
		return res.Err()
	})
	if err != nil {
		t.Fatal("independent TC-27 SQL evidence unavailable")
	}
	return c
}

const erasureMarker = "synthetic_erasure_probe"

func (r erasureRun) seed(t *testing.T, s *repo.Store, db *sdk.Driver) {
	t.Helper()
	if r.snapshot(t, db) != (erasureCounts{}) {
		t.Fatal("selected profile is not empty")
	}
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.Users.Save(ctx, entity.User{UserID: r.uid, Name: "Синтетический тест", Phone: matrixAlias}); err != nil {
		t.Fatal("cannot create synthetic profile")
	}
	draft := entity.BookingDraft{Restaurant: "Тестовый зал", RestaurantNorm: "тест", Phone: matrixAlias, VenueType: "restaurant", Guests: 2, StartsAt: now.Add(48 * time.Hour)}
	b := entity.Booking{UserID: r.uid, ID: logic.ID(), BookingDraft: draft, UserName: "Тест", Status: "confirmed", LastCallID: logic.ID(), StartedAt: now, CreatedAt: now, UpdatedAt: now}
	h := entity.BookingChange{UserID: r.uid, ID: logic.ID(), BookingID: b.ID, NewParams: draft, Action: "created", Outcome: "agreed", CallID: b.LastCallID, StartedAt: now, CreatedAt: now}
	if err := s.Bookings.Create(ctx, &b, &h); err != nil {
		t.Fatal("cannot seed booking and history")
	}
	tr := entity.CallTranscript{UserID: r.uid, BookingID: b.ID, CallID: b.LastCallID, TaskID: logic.ID(), TaskType: entity.NewBooking, StartedAt: now, CreatedAt: now, EndReason: "farewell",
		Transcript: []entity.TranscriptEntry{{Role: "callee", Text: "Синтетическое подтверждение"}}}
	if err := s.Transcripts.Save(ctx, &tr); err != nil {
		t.Fatal("cannot seed transcript")
	}
	p := entity.Preference{UserID: r.uid, ID: logic.ID(), FactKey: logic.ID(), Version: 1, IsActive: true, Category: entity.Hall,
		Value: "тихий зал", NormKey: "тихий зал", ValueNormalized: "тихий зал", SourceRef: "manual", SourceType: "manual", Embedding: make([]float32, 256), StartedAt: now, CreatedAt: now}
	p.Embedding[0] = 1
	if err := s.Preferences.AddVersion(ctx, &p, ""); err != nil {
		t.Fatal("cannot seed preference")
	}
	if err := s.Events.WriteBatch(ctx, []entity.Event{{ID: r.event, UserID: r.uid, Type: erasureMarker, TS: now, StartedAt: now}}); err != nil {
		t.Fatal("cannot seed event")
	}

	saved, err := s.Bookings.Get(ctx, r.uid, b.ID)
	if err != nil || saved.LastCallID != tr.CallID || !saved.StartsAt.Equal(draft.StartsAt) {
		t.Fatal("booking round trip failed")
	}
	history, err := s.Bookings.History(ctx, r.uid, b.ID)
	if err != nil || len(history) != 1 || history[0].ID != h.ID || history[0].CallID != tr.CallID {
		t.Fatal("history round trip failed")
	}
	fact, err := s.Preferences.Get(ctx, r.uid, p.ID)
	if err != nil || fact.Value != p.Value || !slices.Equal(fact.Embedding, p.Embedding) {
		t.Fatal("preference round trip failed")
	}
	proof := readMatrixProof(t, db, r.uid)
	if proof.transcripts != 1 || proof.callID != tr.CallID || proof.bookingID != b.ID || !slices.Equal(proof.lines, tr.Transcript) {
		t.Fatal("transcript round trip failed")
	}
}

func (r erasureRun) intact(t *testing.T, db *sdk.Driver) {
	t.Helper()
	c := r.snapshot(t, db)
	if c.rows != [4]uint64{1, 1, 1, 1} || c.deleted != [4]uint64{} || c.due != [4]uint64{} ||
		c.profiles != 1 || !c.cleared.IsZero() || c.pending != 0 || c.identified != 1 || c.kind != erasureMarker || c.key != fmt.Sprintf("u:%d", r.uid) {
		t.Fatal("expected intact synthetic memory and identified probe")
	}
}

func (r erasureRun) exercise(t *testing.T, store *repo.Store, db *sdk.Driver) {
	t.Helper()
	r.seed(t, store, db)
	r.intact(t, db)
	// Isolate ancillary analytics. Post-clear /memory and /bookings must not
	// introduce fresh identified activity while we inspect the original event.
	isolated := *store
	isolated.Eraser = matrixEraser{store.Eraser}
	isolated.Events = &matrixAudit{}
	api := &loadTelegram{replies: map[int64][]loadReply{}, notices: map[int64]loadReply{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 3 * time.Second
	telegram, err := tele.NewBot(tele.Settings{URL: srv.URL, Token: "synthetic", Client: client, Synchronous: true, OnError: func(error, tele.Context) { api.bad.Add(1) }})
	if err != nil {
		t.Fatal("local Telegram fixture failed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cfg := &config.Config{AllowedUsers: map[int64]bool{r.uid: true}, MemoryEnabled: true, Shards: 1, Queue: 8, Debounce: time.Second, YDBTimeout: 3 * time.Second}
	caller := &faultCaller{}
	model := &loadModel{}
	handler := NewHandler(ctx, cfg, &isolated, caller, model)
	handler.Register(telegram)
	defer func() { cancel(); handler.Wait() }()
	chat := &conversation{loadHarness: &loadHarness{h: handler, tg: telegram, api: api}, t: t, uid: r.uid}
	chat.message("/memory", "тихий зал")
	chat.message("/bookings", "Тестовый зал")
	warning := chat.message("/forget", "Активных броней: 1")
	if warning.data["fn"] == "" || warning.data["fa"] == "" {
		t.Fatal("incomplete confirmation choices")
	}
	chat.click(warning.data["fn"], "Память сохранена")
	r.intact(t, db)
	chat.message("/memory", "тихий зал")
	chat.message("/bookings", "Тестовый зал")
	again := chat.message("/forget", "Активных броней: 1")
	if again.data["fa"] == "" || again.data["fa"] == warning.data["fa"] {
		t.Fatal("missing fresh confirmation")
	}
	chat.click(again.data["fa"], "Память очищена")
	confirmed := time.Now()
	select {
	case <-time.After(5 * time.Second):
	case <-ctx.Done():
		t.Fatal("cancelled before five-second check")
	}
	chat.message("/memory", "Я пока ничего о вас не запомнил")
	chat.message("/bookings", "Активных броней нет")
	if api.bad.Load() != 0 || caller.requests.Load() != 0 || model.parses.Load() != 0 || model.extracts.Load() != 0 || model.embeds.Load() != 0 {
		t.Fatal("unexpected service activity")
	}
	t.Logf("TC-27: cancellation preserved records; confirmed clear; checked empty UI after 5s, completed in %v including reads", time.Since(confirmed))
}

// The eraser writes memory_cleared and the registration watermark at the
// exact same timestamp. This cross-check rejects mixed IDs from different runs.
func (c erasureCounts) confirmMarker(t *testing.T, db *sdk.Driver) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var n uint64
	err := db.Table().Do(ctx, func(ctx context.Context, s table.Session) error {
		_, res, err := s.Execute(ctx, table.DefaultTxControl(), `
DECLARE $key AS Utf8;
DECLARE $at AS Timestamp;
SELECT COUNT(*) FROM events VIEW idx_events_user
 WHERE user_key=$key AND event_type='memory_cleared'u AND ts=$at;
`, table.NewQueryParameters(
			table.ValueParam("$key", types.TextValue(c.key)),
			table.ValueParam("$at", types.TimestampValueFromTime(c.cleared)),
		))
		if err != nil {
			return err
		}
		defer res.Close()
		if !res.NextResultSet(ctx) || !res.NextRow() {
			return errors.New("missing marker proof")
		}
		if err = res.ScanWithDefaults(&n); err != nil {
			return err
		}
		return res.Err()
	})
	if err != nil || n != 1 {
		t.Fatal("probe and memory_cleared do not share the selected profile's erasure epoch and anonymous key")
	}
}

func (r erasureRun) verify(t *testing.T, db *sdk.Driver, minAge time.Duration) {
	t.Helper()
	c := r.snapshot(t, db)
	if c.profiles != 1 || c.cleared.IsZero() || c.kind != erasureMarker || !regexp.MustCompile("^anon:[0-9a-f]{32}$").MatchString(c.key) || c.identified != 0 {
		t.Fatal("missing matching clear boundary, retained original user key or unverified marker anonymization")
	}
	c.confirmMarker(t, db)
	if c.deleted != c.rows || c.due != c.rows {
		t.Fatal("a retained row lacks its deletion or purge marker")
	}
	age := time.Since(c.cleared)
	t.Logf("TC-27 cleared_at=%s elapsed=%v bookings=%d history=%d preferences=%d transcripts=%d tombstones=%d old_key_events=0 anonymized_marker=1 matched_memory_cleared=1",
		c.cleared.UTC().Format(time.RFC3339Nano), age.Round(time.Second), c.rows[0], c.rows[1], c.rows[2], c.rows[3], c.pending)
	if age < minAge {
		t.Skipf("repeat after %s", c.cleared.Add(minAge).UTC().Format(time.RFC3339Nano))
	}
	removed := c.rows == [4]uint64{}
	if removed {
		t.Log("TC-27: physical removal observed without forcing purge")
	}
	if !removed && c.pending == 0 {
		t.Fatal("private rows remain without a cleanup request")
	}
	t.Run("after_24h", func(t *testing.T) {
		if age < 24*time.Hour {
			t.Skipf("repeat at or after %s", c.cleared.Add(24*time.Hour).UTC().Format(time.RFC3339Nano))
		}
		if !removed || c.pending != 0 {
			t.Fatal("physical removal or cleanup queue still incomplete after 24h")
		}
	})
}

func TestPilotBackgroundErasure(t *testing.T) {
	if os.Getenv("PILOT_ERASURE_CONFIRM") != "synthetic-only" {
		t.Skip("requires explicit synthetic-only erasure opt-in")
	}
	dsn, token := os.Getenv("YDB_TEST_DSN"), os.Getenv("PILOT_YDB_IAM_TOKEN")
	if dsn == "" || token == "" {
		t.Fatal("missing YDB test configuration")
	}
	uid, hasUID := os.LookupEnv("PILOT_ERASURE_UID")
	event, hasEvent := os.LookupEnv("PILOT_ERASURE_EVENT_ID")
	interval, hasInterval := os.LookupEnv("PILOT_ERASURE_RECHECK_AFTER")
	var r erasureRun
	var age time.Duration
	if hasUID || hasEvent || hasInterval {
		var err error
		r.uid, err = strconv.ParseInt(uid, 10, 64)
		r.event = event
		if err != nil || !r.valid() {
			t.Fatal("readback requires the synthetic UID and probe ID from one run")
		}
		if hasInterval {
			age, err = time.ParseDuration(interval)
			if err != nil || age < 0 || age > 24*time.Hour {
				t.Fatal("expected a recheck interval between 0 and 24h")
			}
		}
	} else {
		n, err := strconv.ParseInt(logic.ID()[:13], 16, 64)
		if err != nil || n == 0 {
			t.Fatal("cannot select synthetic profile")
		}
		r = erasureRun{uid: (1 << 52) + n, event: logic.ID()}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store, err := ydb.OpenPilotStore(ctx, dsn, token)
	if err != nil {
		t.Fatal("pilot store unavailable")
	}
	defer store.Close(context.Background())
	db, err := sdk.Open(ctx, dsn, sdk.WithAccessTokenCredentials(token), yc.WithInternalCA())
	if err != nil {
		t.Fatal("independent SQL verification unavailable")
	}
	defer db.Close(context.Background())
	if !hasUID && !hasEvent && !hasInterval {
		t.Logf("synthetic run PILOT_ERASURE_UID=%d PILOT_ERASURE_EVENT_ID=%s", r.uid, r.event)
		r.exercise(t, store, db)
	}
	r.verify(t, db, age)
}
