//go:build pilot

package bot

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"
	"tg_bot/config"
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/llm"
	"tg_bot/internal/repo/memorytest"
	"tg_bot/internal/repo/quota"
	"tg_bot/internal/repo/ydb"
	"tg_bot/internal/usecase"
)

const faultRequest = "Перенеси бронь на час позже"

// Supply exactly one real client method. Extraction, embedding and judging
// remain the local fixture even when the VM test uses a real YDB profile.
type faultModel struct {
	*loadModel
	parser usecase.IntentParser
}

func (m *faultModel) Parse(ctx context.Context, s string, at time.Time) (*usecase.Intent, error) {
	if m.parser == nil {
		return m.loadModel.Parse(ctx, s, at)
	}
	m.parses.Add(1)
	return m.parser.Parse(ctx, s, at)
}

// There is deliberately no dialer, endpoint, credential or working call path.
type faultCaller struct{ requests atomic.Int32 }

func (c *faultCaller) Parse(context.Context, string) (*entity.ParsedCall, error) {
	c.requests.Add(1)
	return nil, errors.New("unexpected number lookup")
}
func (c *faultCaller) StartCall(context.Context, string, string, string, bool) (string, <-chan entity.CallEvent, func(string, string) error, error) {
	c.requests.Add(1)
	return "", nil, nil, errors.New("unexpected call")
}

// HTTP/1.1 exercises the model adapter. Cleartext HTTP/2 is for the local
// anonymous gRPC client only. Reset the accepted TCP socket before parsing.
func faultEndpoint(t *testing.T, mode string) (string, *atomic.Int32) {
	t.Helper()
	var seen atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
		if mode == "timeout" {
			select {
			case <-r.Context().Done():
			case <-t.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	if mode == "reset" {
		srv.Config.ConnState = func(conn net.Conn, state http.ConnState) {
			if state == http.StateNew {
				seen.Add(1)
				if tcp, ok := conn.(*net.TCPConn); ok {
					_ = tcp.SetLinger(0)
				}
				_ = conn.Close()
			}
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL, &seen
}

func TestTC32NetworkFaults(t *testing.T) {
	runTC32(t, memorytest.New())
}

// Explicitly opt in only on the VM. No migrations, real Telegram, provider
// credentials for the LLM, voice service, PSTN or changes to network rules.
func TestTC32NetworkFaultsYDB(t *testing.T) {
	if os.Getenv("CONCIERGE_FAULT_YDB") != "synthetic-only" {
		t.Skip("requires explicit synthetic-only VM run")
	}
	dsn := os.Getenv("YDB_TEST_DSN")
	if !strings.HasPrefix(dsn, "grpcs://") {
		t.Fatal("expected a TLS YDB_TEST_DSN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	c, err := ydb.NewClient(ctx, dsn, "metadata")
	if err != nil {
		t.Fatal("cannot initialize test YDB")
	}
	defer c.Close(context.Background())
	s := memorytest.New()
	s.Users = ydb.NewUserRepository(c)
	s.Calls = ydb.NewUsedCallsRepository(c)
	runTC32(t, s)
}

func runTC32(t *testing.T, base *repo.Store) {
	t.Helper()
	t.Setenv("LLM_TOTAL_LIMIT", "")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost,::1")
	t.Setenv("no_proxy", "127.0.0.1,localhost,::1")
	ctx := t.Context()
	uid := int64(1<<52) + time.Now().UnixMicro()
	if _, err := base.Users.Get(ctx, uid); !errors.Is(err, repo.ErrUserNotFound) {
		t.Fatal("expected an unused synthetic profile")
	}
	if n, err := base.Calls.GetTodayCount(ctx, uid); err != nil || n != 0 {
		t.Fatal("expected unused synthetic quota")
	}
	if err := base.Users.Save(ctx, entity.User{UserID: uid, Name: "Тест", Phone: "70000000000"}); err != nil {
		t.Fatal("synthetic profile write failed")
	}
	if err := base.Calls.EnsureAtLeast(ctx, uid, 1); err != nil {
		t.Fatal("synthetic quota write failed")
	}
	now := time.Now()
	b := entity.Booking{UserID: uid, ID: "only-booking", UserName: "Тест", Status: "confirmed", CreatedAt: now, StartedAt: now,
		BookingDraft: entity.BookingDraft{Restaurant: "Тест", Phone: "70000000000", StartsAt: now.Add(24 * time.Hour), Guests: 2}}
	change := entity.BookingChange{UserID: uid, ID: "initial", BookingID: b.ID, Action: "created", CreatedAt: now}
	if err := base.Bookings.Create(ctx, &b, &change); err != nil {
		t.Fatal("synthetic booking setup failed")
	}
	if _, fast := usecase.ParseSimple(faultRequest, now); fast {
		t.Fatal("test phrase must exercise the model client")
	}
	// This positive control prevents unrelated denials from passing the fault tests.
	if !t.Run("healthy", func(t *testing.T) { checkTC32(t, base, uid, "", "") }) {
		return
	}
	for _, client := range []string{"llm", "ydb"} {
		for _, mode := range []string{"timeout", "reset", "503"} {
			t.Run(client+"_"+mode, func(t *testing.T) { checkTC32(t, base, uid, client, mode) })
		}
	}
}

func checkTC32(t *testing.T, base *repo.Store, uid int64, service, mode string) {
	t.Helper()
	store := *base
	ledger, err := quota.New(base.Calls, t.TempDir(), "synthetic-key-for-isolated-test")
	if err != nil || ledger.Register(t.Context(), uid) != nil {
		t.Fatal("unable to prime synthetic quota journal")
	}
	store.Calls = ledger
	model := &faultModel{loadModel: &loadModel{}}
	var hits *atomic.Int32
	if service != "" {
		var url string
		url, hits = faultEndpoint(t, mode)
		if service == "llm" {
			client, err := llm.NewClient(llm.Config{BaseURL: url + "/v1", APIKey: "synthetic", FolderID: "synthetic", MemoryModelURI: "synthetic", Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal("cannot initialize loopback model")
			}
			model.parser = client
		} else {
			client, err := ydb.NewClient(t.Context(), "grpc://"+strings.TrimPrefix(url, "http://")+"/local", "anonymous")
			if err != nil {
				t.Fatal("cannot initialize loopback YDB")
			}
			defer client.Close(context.Background())
			store.Users = ydb.NewUserRepository(client)
		}
	}
	api := &loadTelegram{replies: map[int64][]loadReply{}, notices: map[int64]loadReply{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	telegram, err := tele.NewBot(tele.Settings{URL: srv.URL, Token: "synthetic", Client: srv.Client(), Synchronous: true, OnError: func(error, tele.Context) { api.bad.Add(1) }})
	if err != nil {
		t.Fatal("cannot initialize loopback Telegram")
	}
	caller := &faultCaller{}
	ctx, cancel := context.WithCancel(t.Context())
	cfg := &config.Config{MemoryEnabled: true, AllowedUsers: map[int64]bool{uid: true}, Shards: 1, Queue: 12, Debounce: 50 * time.Millisecond, Threshold: .9, YDBTimeout: 2 * time.Second}
	h := NewHandler(ctx, cfg, &store, caller, model)
	h.Register(telegram)
	defer func() { cancel(); h.Wait() }()
	harness := loadHarness{h: h, tg: telegram, api: api}
	started := time.Now()
	harness.send(uid, 1, faultRequest)
	elapsed := time.Since(started)
	reply, n := api.last(uid)
	if n != 1 || api.bad.Load() != 0 || elapsed > 10*time.Second {
		t.Fatalf("expected one Telegram response within 10s, got %d in %v", n, elapsed)
	}
	if service == "" {
		if reply.data["cf"] == "" || !strings.Contains(reply.text, "Перенести бронь") {
			t.Fatal("healthy request did not reach reschedule confirmation")
		}
	} else {
		if hits.Load() == 0 {
			t.Fatal("no connection to the fault endpoint")
		}
		if reply.text != usecase.Unavailable || len(reply.data) > 0 {
			t.Fatal("expected the exact memory outage message without buttons")
		}
		session := h.session(uid)
		session.Lock()
		pending := session.Task != nil || session.call != nil
		session.Unlock()
		if pending {
			t.Fatal("failed request left a pending or active call")
		}
	}
	if service == "ydb" && model.parses.Load() != 0 || service != "ydb" && model.parses.Load() != 1 {
		t.Fatal("unexpected intent parsing path")
	}
	if caller.requests.Load() != 0 {
		t.Fatal("caller reached despite unavailable memory or missing confirmation")
	}
	if count, err := base.Calls.GetTodayCount(t.Context(), uid); err != nil || count != 1 {
		t.Fatal("call quota changed")
	}
	for _, event := range harness.events(t) {
		if event.Type == "task_confirmed" || event.Type == "call_started" {
			t.Fatal("unexpected call event")
		}
	}
	t.Logf("TC-32 response=%s duration=%v caller_requests=0 quota=unchanged", map[bool]string{true: "confirmation", false: "memory_unavailable"}[service == ""], elapsed)
}
