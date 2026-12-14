//go:build pilot

package bot

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"
	"tg_bot/config"
	"tg_bot/internal/caller"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/llm"
	"tg_bot/internal/repo/ydb"
	"tg_bot/internal/usecase"
)

// TestPilotBooking exercises an actual deployed voice service and YDB. Only the
// Telegram client is simulated. Both aliases are reserved by the PBX and the
// voice service, and neither can be dialled as an external phone number.
func TestPilotBooking(t *testing.T) {
	dest := os.Getenv("PILOT_TEST_ALIAS")
	if dest != "70000000000" && dest != "70000000001" {
		t.Skip("opt in to a reserved test line only")
	}
	if os.Getenv("LLM_TOTAL_LIMIT") == "" || os.Getenv("LLM_STATE_DIR") == "" {
		t.Fatal("set a test allowance")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := &config.Config{MemoryEnabled: true, Shards: 1, Queue: 12, Debounce: 150 * time.Millisecond, Threshold: .9, YDBTimeout: 3 * time.Second}
	model, err := llm.NewClient(llm.Config{APIKey: os.Getenv("YC_API_KEY"), FolderID: os.Getenv("YC_FOLDER_ID"), ModelURI: os.Getenv("LLM_MODEL_URI"), MemoryModelURI: os.Getenv("LLM_MEMORY_MODEL_URI"), Timeout: 8 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	var store *repo.Store
	voice := "ws://127.0.0.1:8080"
	if token := os.Getenv("PILOT_YDB_IAM_TOKEN"); token != "" {
		if dest != matrixAlias || os.Getenv("PILOT_MATRIX_CONFIRM") != "isolated-pbx" {
			t.Fatal("the isolated test driver supports loopback calls only")
		}
		voice = "ws://127.0.0.1:18080"
		store, err = ydb.OpenPilotStore(ctx, os.Getenv("YDB_TEST_DSN"), token)
	} else {
		store, err = ydb.New(ctx, os.Getenv("YDB_TEST_DSN"), "metadata")
	}
	if err != nil {
		t.Fatal("pilot database is unavailable")
	}
	defer store.Close(context.Background())
	store.Eraser = matrixEraser{store.Eraser}
	store.Events = &matrixAudit{}
	// Synthetic IDs stay outside Telegram's 52-bit user range, within a JSON-safe integer.
	uid := int64(1<<52) + time.Now().UnixMicro()
	if _, err = store.Users.Get(ctx, uid); !errors.Is(err, repo.ErrUserNotFound) {
		t.Fatal("expected unused synthetic profile")
	}
	api := &loadTelegram{replies: map[int64][]loadReply{}, notices: map[int64]loadReply{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	b, err := tele.NewBot(tele.Settings{URL: srv.URL, Token: "synthetic", Client: srv.Client(), Synchronous: true, OnError: func(error, tele.Context) { api.bad.Add(1) }})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(ctx, cfg, store, caller.NewClient(voice, os.Getenv("CALLER_AUTH_TOKEN")), model)
	h.Register(b)
	defer func() { cancel(); h.Wait() }()
	c := &conversation{loadHarness: &loadHarness{h: h, tg: b, api: api}, t: t, uid: uid}
	c.signup()
	c.message("Я всегда прошу тихий зал", "Принял")
	loadUntil(t, 12*time.Second, func() bool { return api.notice(uid).data["pf"] != "" })
	c.message("/memory", "тихий зал")
	started := time.Now()
	r := c.message("Забронируй столик в ресторане Сосны на завтра в 19:00 на двоих, телефон "+dest, "Забронировать")
	for _, s := range []string{"Сосны", dest, "19:00", "2 гостя", "тихий зал"} {
		if !strings.Contains(r.text, s) {
			t.Fatal("incorrect confirmation", r.text)
		}
	}
	if n, e := store.Calls.GetTodayCount(ctx, uid); e != nil || n != 0 {
		t.Fatal("unexpected usage before confirmation")
	}
	t.Logf("consent prompt verified in %v, no call reserved", time.Since(started))
	confirm := func(r loadReply, expected string) {
		t.Helper()
		if !strings.Contains(r.text, dest) || r.data["cf"] == "" {
			t.Fatal("wrong test line or missing confirmation")
		}
		session := h.session(uid)
		session.Lock()
		task := session.Task
		safe := task != nil && task.Booking.Phone == dest && task.UserID == uid
		session.Unlock()
		if !safe {
			t.Fatal("test destination mismatch")
		}
		_, start := api.last(uid)
		c.press(t, uid, r.data["cf"])
		// Give the optional test-line observer a signal only after the caller
		// accepted this particular synthetic task on the exclusive probe route.
		if dest == "70000000001" {
			session.Lock()
			accepted := session.call != nil && session.call.Task == task && session.call.ID != ""
			session.Unlock()
			if accepted {
				t.Log("synthetic operator probe accepted")
			}
		}
		loadUntil(t, 110*time.Second, func() bool { session.Lock(); defer session.Unlock(); return session.call == nil })
		result, _ := api.last(uid)
		api.mu.Lock()
		for _, response := range api.replies[uid][start:] {
			if strings.Contains(response.text, "Звонок завершён") {
				t.Log("synthetic test line transcript", response.text)
			}
		}
		api.mu.Unlock()
		if !strings.Contains(result.text, expected) || strings.Contains(result.text, "Не удалось") {
			t.Fatalf("expected %q, got %q", expected, result.text)
		}
		if expected == "подтверждена" && strings.Contains(result.text, "Не все пожелания") {
			t.Fatal("the test line did not mention the confirmed quiet-hall request")
		}
		t.Log("verified", expected)
	}
	mode := os.Getenv("PILOT_TEST_MODE")
	if mode == "refusal" || mode == "no_answer" {
		expected := "Ресторан отказал"
		if mode == "no_answer" {
			expected = "Не дозвонились"
		}
		confirm(r, expected)
		c.message("/bookings", "Активных броней нет")
		if n, e := store.Calls.GetTodayCount(ctx, uid); e != nil || n != 1 {
			t.Fatal("failed attempt not charged once")
		}
		warning := c.message("/forget", "Активных броней: 0")
		c.click(warning.data["fa"], "Память очищена")
		return
	}
	confirm(r, "подтверждена")
	if n, e := store.Calls.GetTodayCount(ctx, uid); e != nil || n != 1 {
		t.Fatal("invalid daily call count")
	}
	if b, e := store.Bookings.ListActive(ctx, uid, time.Now()); e != nil || len(b) != 1 || b[0].Phone != dest || b[0].LastCallID == "" || b[0].Guests != 2 {
		t.Fatal("missing or incorrect booking")
	}
	c.message("/bookings", "подтверждена")
	c.message("Перенеси встречу в ресторане на час позже", "19:00 → 20:00")
	c.click(c.last("20:00").data["cx"], "Изменений нет")
	c.message("Отмени завтрашнюю бронь", "Отменить бронь")
	c.click(c.last("Отменить").data["cx"], "Изменений нет")
	c.message("Как в прошлый раз в Соснах на пятницу в 19:00", "2 гостя")
	c.click(c.last("2 гостя").data["cx"], "Изменений нет")
	if n, e := store.Calls.GetTodayCount(ctx, uid); e != nil || n != 1 {
		t.Fatal("another call was debited")
	}
	wantActive := "1"
	switch mode {
	case "changes":
		confirm(c.message("Перенеси встречу в ресторане на час позже", "19:00 → 20:00"), "20:00")
		details := c.message("/bookings", "20:00")
		c.click(details.data["bk"], "19:00 → 20:00")
		confirm(c.message("Отмени завтрашнюю бронь", "Отменить бронь"), "Бронь отменена")
		c.message("/bookings", "Активных броней нет")
		c.message("Как в прошлый раз в Соснах на завтра в 19:00", usecase.LimitText)
		if n, e := store.Calls.GetTodayCount(ctx, uid); e != nil || n != 3 {
			t.Fatal("bad quota after reschedule and cancellation")
		}
		wantActive = "0"
	case "repeat":
		confirm(c.message("Забронируй как в прошлый раз в Соснах на завтра в 19:00", "2 гостя"), "подтверждена")
		c.message("Перенеси бронь на час позже", "Какую бронь?")
		if n, e := store.Calls.GetTodayCount(ctx, uid); e != nil || n != 2 {
			t.Fatal("bad quota after repeat")
		}
		wantActive = "2"
	}
	warning := c.message("/forget", "Активных броней: "+wantActive)
	c.click(warning.data["fa"], "Память очищена")
	c.message("/memory", "ничего")
	c.message("/bookings", "Активных броней нет")
	if api.bad.Load() != 0 {
		t.Fatalf("%d Telegram adapter errors", api.bad.Load())
	}
	t.Log("verified synthetic booking, change and cancel previews, repeat, daily quota and forget")
}
