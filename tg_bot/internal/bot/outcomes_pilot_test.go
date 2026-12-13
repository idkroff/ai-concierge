//go:build pilot

package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"github.com/ydb-platform/ydb-go-sdk/v3/table"
	"github.com/ydb-platform/ydb-go-sdk/v3/table/types"
	yc "github.com/ydb-platform/ydb-go-yc"
	tele "gopkg.in/telebot.v3"

	"tg_bot/config"
	"tg_bot/internal/caller"
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/llm"
	"tg_bot/internal/repo/ydb"
	"tg_bot/internal/usecase"
)

const matrixAlias = "70000000000"

// Only the operator configures the isolated PBX fixture. None of these
// expectations are passed to the agent, the model, the caller or the database.
type matrixExpectation struct{ status, history, reply string }

var matrixGroups = map[string]matrixExpectation{
	"success":   {"confirmed", "agreed", "подтверждена"},
	"refusal":   {"rejected", "refused", "Ресторан отказал ("},
	"no_answer": {"no_answer", "no_answer", "Не дозвонились"},
	"cancelled": {"", "cancelled", "Звонок отменён до разговора."},
}

// The test must not process the application's unrelated deletion queue.
type matrixEraser struct{ repo.MemoryEraser }

func (matrixEraser) Purge(context.Context) (int, error) { return 0, nil }

// Keep synthetic analytics out of the participant event table and reports.
// Inspect the original events here. Business records are written/read via YDB.
type matrixAudit struct {
	sync.Mutex
	events []entity.Event
}

func (a *matrixAudit) WriteBatch(_ context.Context, batch []entity.Event) error {
	a.Lock()
	defer a.Unlock()
	a.events = append(a.events, batch...)
	return nil
}
func (a *matrixAudit) verify(t *testing.T, uid int64, taskID, bookingID, callID, reason string, want matrixExpectation) {
	t.Helper()
	a.Lock()
	defer a.Unlock()
	order := []string{"task_confirmed", "call_started", "call_result"}
	pos := 0
	for _, e := range a.events {
		if e.UserID != uid {
			t.Fatal("unexpected participant in synthetic events")
		}
		switch e.Type {
		case "task_confirmed", "call_started", "call_result":
			if pos >= len(order) || e.Type != order[pos] || e.TaskID != taskID || e.BookingID != bookingID || e.TaskType != entity.NewBooking {
				t.Fatal("missing or duplicate approval, start or result")
			}
			pos++
			if e.Type != "task_confirmed" && e.Attrs["call_id"] != callID {
				t.Fatal("call ID mismatch")
			}
			if e.Type == "call_result" && (e.Attrs["end_reason"] != reason || e.Attrs["status"] != want.history || e.Attrs["agreed"] != (want.status == "confirmed") || e.Attrs["refused"] != (want.status == "rejected")) {
				t.Fatal("event outcome does not match the scenario")
			}
		}
	}
	if pos != len(order) {
		t.Fatal("incomplete synthetic event stream")
	}
}

// The real WS client streams through this observer unchanged. Restrict each
// profile to a single explicitly authorized request on the reserved PBX line.
type matrixLine struct {
	client     *caller.Client
	callID     string
	permit     atomic.Pointer[string]
	attempts   atomic.Int32
	originated chan struct{}
	answered   atomic.Bool
	ended      chan string
}

func (m *matrixLine) Parse(context.Context, string) (*entity.ParsedCall, error) {
	return nil, errors.New("matrix requires explicit isolated destination")
}
func (m *matrixLine) StartCall(ctx context.Context, id, phone, text string, interactive bool) (string, <-chan entity.CallEvent, func(string, string) error, error) {
	key := m.permit.Swap(nil)
	if m.attempts.Add(1) != 1 || key == nil || *key != id || phone != matrixAlias || interactive {
		return "", nil, nil, errors.New("matrix denied unexpected call")
	}
	callID, input, reply, err := m.client.StartCall(ctx, id, phone, text, interactive)
	if err != nil {
		return "", nil, nil, err
	}
	m.callID = callID
	forwarded := make(chan entity.CallEvent, 32)
	go func() {
		defer close(forwarded)
		defer close(m.ended)
		for ev := range input {
			switch ev.Type {
			case "asterisk.originate_sent":
				select {
				case m.originated <- struct{}{}:
				default:
				}
			case "asterisk.audiosocket_ready", "yandex.input_transcript":
				m.answered.Store(true)
			case "call.ended":
				var payload struct {
					Reason string `json:"reason"`
				}
				if json.Unmarshal(ev.Payload, &payload) == nil {
					m.ended <- payload.Reason
				}
			}
			forwarded <- ev
		}
	}()
	return callID, forwarded, reply, nil
}

type matrixProof struct {
	bookings, history                       uint64
	transcripts                             int
	callID, bookingID, taskID, kind, reason string
	lines                                   []entity.TranscriptEntry
}

// A separate read-only query checks all statuses, including no_answer and
// rejected, which ListActive and ListForMatching would both conceal.
func readMatrixProof(t *testing.T, db *sdk.Driver, uid int64) matrixProof {
	t.Helper()
	if uid <= 1<<52 || uid >= 1<<53 {
		t.Fatal("not a synthetic user")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var proof matrixProof
	err := db.Table().Do(ctx, func(ctx context.Context, s table.Session) error {
		proof = matrixProof{}
		_, rows, err := s.Execute(ctx, table.DefaultTxControl(), `
 DECLARE $uid AS Int64;
 SELECT COUNT(*) FROM bookings WHERE user_id=$uid;
 SELECT COUNT(*) FROM booking_history WHERE user_id=$uid;
 SELECT call_id, booking_id, task_id, task_type, end_reason, transcript FROM call_transcripts WHERE user_id=$uid;
 `, table.NewQueryParameters(table.ValueParam("$uid", types.Int64Value(uid))))
		if err != nil {
			return err
		}
		defer rows.Close()
		for _, n := range []*uint64{&proof.bookings, &proof.history} {
			if !rows.NextResultSet(ctx) || !rows.NextRow() {
				return errors.New("missing matrix count")
			}
			if err = rows.ScanWithDefaults(n); err != nil {
				return err
			}
		}
		if !rows.NextResultSet(ctx) || rows.CurrentResultSet().Truncated() {
			return errors.New("incomplete transcript result")
		}
		for rows.NextRow() {
			var data []byte
			if err = rows.ScanWithDefaults(&proof.callID, &proof.bookingID, &proof.taskID, &proof.kind, &proof.reason, &data); err != nil {
				return err
			}
			if err = json.Unmarshal(data, &proof.lines); err != nil {
				return err
			}
			proof.transcripts++
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal("matrix YDB evidence query failed")
	}
	return proof
}

func verifyMatrixProof(t *testing.T, store *repo.Store, db *sdk.Driver, uid int64, taskID, bookingID, callID string, when time.Time, reason string, want matrixExpectation) {
	t.Helper()
	proof := readMatrixProof(t, db, uid)
	if want.status == "" {
		if reason != "cancelled" || proof.bookings != 0 || proof.history != 0 || proof.transcripts != 0 {
			t.Fatal("cancelled call created records or lacked a cancellation event")
		}
		return
	}
	if proof.bookings != 1 || proof.history != 1 || proof.transcripts != 1 {
		t.Fatalf("expected one linked booking/history/transcript, got %d/%d/%d", proof.bookings, proof.history, proof.transcripts)
	}
	if proof.bookingID != bookingID || proof.taskID != taskID || proof.kind != string(entity.NewBooking) || proof.callID != callID || proof.reason != reason {
		t.Fatal("transcript does not match the confirmed task and WS termination")
	}
	spoken := false
	for _, line := range proof.lines {
		if line.Role == usecase.RoleCallee && strings.TrimSpace(line.Text) != "" {
			spoken = true
		}
	}
	if want.status == "no_answer" {
		if spoken || reason != "no_answer" && reason != "audiosocket_timeout" && reason != "timeout" {
			t.Fatal("no-answer fixture did not end with an unanswered call")
		}
	} else if !spoken || reason != "farewell" && reason != "abonent_hangup" {
		t.Fatal("missing restaurant speech or unexpected disconnect")
	}
	row, err := store.Bookings.Get(t.Context(), uid, bookingID)
	if err != nil || row == nil || row.Status != want.status || row.LastCallID != proof.callID || row.UserID != uid || row.ID != bookingID ||
		row.UserName != "Анна" || row.Restaurant != "Сосны" || row.Phone != matrixAlias || row.Guests != 2 ||
		!row.StartsAt.Equal(when) || row.CreatedAt.IsZero() || row.UpdatedAt.IsZero() {
		t.Fatal("wrong status or incomplete booking")
	}
	history, err := store.Bookings.History(t.Context(), uid, bookingID)
	if err != nil || len(history) != 1 {
		t.Fatal("booking history missing")
	}
	event := history[0]
	if event.Action != "created" || event.Outcome != want.history || event.CallID != proof.callID ||
		event.BookingID != bookingID || event.UserID != uid || event.ID == "" || event.CreatedAt.IsZero() ||
		!event.NewParams.StartsAt.Equal(when) || event.NewParams.Guests != 2 || event.NewParams.Phone != matrixAlias || event.NewParams.Restaurant != "Сосны" {
		t.Fatal("booking history does not match the expected outcome")
	}
	if want.status == "rejected" && strings.TrimSpace(event.OutcomeReason) == "" {
		t.Fatal("refusal reason missing")
	}
}

func runMatrixCall(t *testing.T, store *repo.Store, db *sdk.Driver, model usecase.Model, client *caller.Client, uid int64, want matrixExpectation) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if uid <= 1<<52 || uid >= 1<<53 {
		t.Fatal("not a synthetic profile")
	}
	if _, err := store.Users.Get(ctx, uid); !errors.Is(err, repo.ErrUserNotFound) {
		t.Fatal("profile is not fresh")
	}
	before := readMatrixProof(t, db, uid)
	if before.bookings != 0 || before.history != 0 || before.transcripts != 0 {
		t.Fatal("synthetic profile already has memory")
	}
	line := &matrixLine{client: client, originated: make(chan struct{}, 1), ended: make(chan string, 1)}
	cfg := &config.Config{MemoryEnabled: true, AllowedUsers: map[int64]bool{uid: true}, Shards: 1, Queue: 8, Debounce: 150 * time.Millisecond, Threshold: .9, YDBTimeout: 3 * time.Second}
	api := &loadTelegram{replies: map[int64][]loadReply{}, notices: map[int64]loadReply{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	tg, err := tele.NewBot(tele.Settings{URL: srv.URL, Token: "synthetic", Client: srv.Client(), Synchronous: true, OnError: func(error, tele.Context) { api.bad.Add(1) }})
	if err != nil {
		t.Fatal("local Telegram adapter unavailable")
	}
	isolated := *store
	audit := &matrixAudit{}
	isolated.Events = audit
	h := NewHandler(ctx, cfg, &isolated, line, model)
	h.Register(tg)
	defer func() { cancel(); h.Wait() }()
	c := &conversation{loadHarness: &loadHarness{h: h, tg: tg, api: api}, t: t, uid: uid}
	c.signup()
	start := time.Now().In(usecase.Moscow)
	prompt := c.message("Забронируй столик в ресторане Сосны на завтра в 19:00 на двоих, телефон "+matrixAlias, "Забронировать")
	s := h.session(uid)
	s.Lock()
	task := s.Task
	s.Unlock()
	if task == nil || !task.Ready || task.Type != entity.NewBooking || task.UserID != uid || task.ID == "" || task.Booking.ID == "" || task.Booking.Phone != matrixAlias ||
		prompt.data["cf"] != "\fcf|"+task.ID || !strings.Contains(prompt.text, matrixAlias) || !strings.Contains(prompt.text, "19:00") || !strings.Contains(prompt.text, "2 гостя") {
		t.Fatal("unexpected confirmation or destination")
	}
	when := time.Date(start.Year(), start.Month(), start.Day()+1, 19, 0, 0, 0, usecase.Moscow)
	if !task.Booking.StartsAt.Equal(when) {
		t.Fatal("unexpected booking date")
	}
	if n, e := store.Calls.GetTodayCount(ctx, uid); e != nil || n != 0 || line.attempts.Load() != 0 {
		t.Fatal("call or reservation before confirmation")
	}
	taskID, bookingID := task.ID, task.Booking.ID
	line.permit.Store(&taskID)
	c.press(t, uid, prompt.data["cf"])
	if line.attempts.Load() != 1 || line.callID == "" {
		t.Fatal("missing or duplicate start request")
	}
	if want.status == "" {
		// Wait for the real AMI originate event, then press the UI button.
		// The isolated PBX must delay Answer in this group.
		select {
		case <-line.originated:
		case <-line.ended:
			t.Fatal("call ended before cancellation")
		case <-time.After(30 * time.Second):
			t.Fatal("originate event missing before cancellation")
		}
		r, _ := api.last(uid)
		if r.data["stop"] != "\fstop|"+taskID || line.answered.Load() {
			t.Fatal("stop button missing or conversation already began")
		}
		c.press(t, uid, r.data["stop"])
	}
	loadUntil(t, 150*time.Second, func() bool { s.Lock(); defer s.Unlock(); return s.call == nil })
	reason, ok := <-line.ended
	if !ok || reason == "" {
		t.Fatal("missing call.ended, transport or provider errors are not valid test outcomes")
	}
	if want.status != "" {
		select {
		case <-line.originated:
		default:
			t.Fatal("PBX originate missing")
		}
	}
	if line.answered.Load() != (want.status == "confirmed" || want.status == "rejected") {
		t.Fatal("PBX answer does not match the scenario")
	}
	result, _ := api.last(uid)
	if !strings.Contains(result.text, want.reply) || strings.Contains(result.text, "Не удалось") || api.bad.Load() != 0 {
		t.Fatal("unexpected final result or Telegram error")
	}
	if n, e := store.Calls.GetTodayCount(ctx, uid); e != nil || n != 1 {
		t.Fatal("expected exactly one charged call")
	}
	flushCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if err := h.events.Flush(flushCtx); err != nil {
		t.Fatal("could not inspect synthetic events")
	}
	audit.verify(t, uid, taskID, bookingID, line.callID, reason, want)
	verifyMatrixProof(t, store, db, uid, taskID, bookingID, line.callID, when, reason, want)
	t.Logf("synthetic profile=%d, WS end=%s, verified outcome=%s, quota=1", uid, reason, want.history)
}

// TestPilotOutcomeMatrix runs one operator-selected group, never all groups
// against the same fixture. Each group uses five different synthetic accounts.
func TestPilotOutcomeMatrix(t *testing.T) {
	if os.Getenv("PILOT_MATRIX_CONFIRM") != "isolated-pbx" {
		t.Skip("requires explicit isolated PBX consent")
	}
	group := os.Getenv("PILOT_MATRIX_GROUP")
	want, ok := matrixGroups[group]
	if !ok || os.Getenv("PILOT_TEST_ALIAS") != matrixAlias {
		t.Fatal("select one matrix group and the isolated PBX alias")
	}
	for _, key := range []string{"YDB_TEST_DSN", "CALLER_AUTH_TOKEN", "YC_API_KEY", "YC_FOLDER_ID", "LLM_STATE_DIR", "LLM_TOTAL_LIMIT"} {
		if strings.TrimSpace(os.Getenv(key)) == "" {
			t.Fatalf("missing %s", key)
		}
	}
	ctx := t.Context()
	model, err := llm.NewClient(llm.Config{APIKey: os.Getenv("YC_API_KEY"), FolderID: os.Getenv("YC_FOLDER_ID"), ModelURI: os.Getenv("LLM_MODEL_URI"), MemoryModelURI: os.Getenv("LLM_MEMORY_MODEL_URI"), Timeout: 8 * time.Second})
	if err != nil {
		t.Fatal("invalid AI test configuration or allowance")
	}
	dsn := os.Getenv("YDB_TEST_DSN")
	var store *repo.Store
	credentials := yc.WithMetadataCredentials()
	if token := os.Getenv("PILOT_YDB_IAM_TOKEN"); token != "" {
		store, err = ydb.OpenPilotStore(ctx, dsn, token)
		credentials = sdk.WithAccessTokenCredentials(token)
	} else {
		store, err = ydb.New(ctx, dsn, "metadata")
	}
	if err != nil {
		t.Fatal("test YDB unavailable")
	}
	defer store.Close(context.Background())
	store.Eraser = matrixEraser{store.Eraser}
	db, err := sdk.Open(ctx, dsn, credentials, yc.WithInternalCA())
	if err != nil {
		t.Fatal("independent readback unavailable")
	}
	defer db.Close(context.Background())
	client := caller.NewClient("ws://127.0.0.1:18080", os.Getenv("CALLER_AUTH_TOKEN"))
	first := int64(1<<52) + time.Now().UnixMicro()
	passed := 0
	for i := range 5 {
		if t.Run(fmt.Sprintf("%s-%d", group, i+1), func(t *testing.T) { runMatrixCall(t, store, db, model, client, first+int64(i), want) }) {
			passed++
		}
	}
	if passed != 5 {
		t.Fatalf("%s: verified %d of 5 attempts, no retries", group, passed)
	}
	count := 5
	if want.status == "" {
		count = 0
	}
	t.Logf("TC-01 synthetic only %s: verified 5/5, bookings=%d history=%d transcripts=%d", group, count, count, count)
}
