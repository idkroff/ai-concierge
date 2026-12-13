package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"
	"tg_bot/config"
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/llm"
	"tg_bot/internal/repo/memorytest"
	"tg_bot/internal/usecase"
)

const loadPreference = "Я всегда прошу тихий зал"

var loadCases = []struct {
	text   string
	action entity.TaskType
}{
	{"Забронируй столик в Пушкине на завтра в 19:00 на двоих", entity.NewBooking},
	{loadPreference, entity.Other},
	{"Перенеси бронь на час позже", entity.Reschedule},
	{"Спасибо", entity.Other},
	{"Отмени мою бронь", entity.Cancel},
	{"Сегодня хочется посидеть на веранде", entity.Other},
	{"Забронируй как в прошлый раз в Пушкине на завтра в 19:00", entity.Repeat},
	{"Хорошо", entity.Other},
	{"Забронируй столик в Пушкине на завтра в 20:00 на двоих", entity.NewBooking},
	{"Перенеси бронь на час позже", entity.Reschedule},
}

type loadModel struct {
	live                                     usecase.Model
	parses, extracts, inputs, embeds, failed atomic.Int32
}

func (m *loadModel) Parse(ctx context.Context, s string, at time.Time) (*usecase.Intent, error) {
	m.parses.Add(1)
	if m.live != nil {
		v, err := m.live.Parse(ctx, s, at)
		if err != nil {
			fmt.Printf("parse error: %v\n", err)
			m.failed.Add(1)
		}
		return v, err
	}
	for _, c := range loadCases {
		if c.text != s {
			continue
		}
		i := &usecase.Intent{Type: c.action}
		switch i.Type {
		case entity.NewBooking, entity.Repeat:
			i.RestaurantName = "Пушкин"
			i.NewDate = "tomorrow"
			i.NewTime = "19:00"
			i.Guests = 2
			if strings.Contains(s, "20:00") {
				i.NewTime = "20:00"
			}
		case entity.Reschedule:
			i.ShiftMinutes = 60
		}
		return i, nil
	}
	return nil, fmt.Errorf("unknown load fixture")
}

func (m *loadModel) Extract(ctx context.Context, msgs []usecase.UserMessage, active []entity.Preference) (out []usecase.ExtractedFact, err error) {
	m.extracts.Add(1)
	defer func() {
		m.inputs.Add(int32(len(msgs)))
		if err != nil {
			m.failed.Add(1)
		}
	}()
	if m.live != nil {
		out, err = m.live.Extract(ctx, msgs, active)
		if err != nil {
			fmt.Printf("extract error: %v\n", err)
		}
		return out, err
	}
	for _, msg := range msgs {
		if msg.Text == loadPreference {
			out = append(out, usecase.ExtractedFact{Category: entity.Hall, SourceMessageID: msg.MessageID, Value: "тихий зал", ValueNormalized: "тихий зал", Permanence: "permanent", Subject: "self", Evidence: "тихий зал"})
		}
	}
	return out, nil
}

func (m *loadModel) Embed(ctx context.Context, s string) ([]float32, error) {
	m.embeds.Add(1)
	if m.live != nil {
		v, err := m.live.Embed(ctx, s)
		if err != nil {
			fmt.Printf("embedding error: %v\n", err)
			m.failed.Add(1)
		}
		return v, err
	}
	v := make([]float32, 256)
	v[0] = 1
	return v, nil
}

func (*loadModel) Judge(context.Context, entity.TaskType, []usecase.TranscriptEntry) (usecase.Outcome, error) {
	return usecase.Outcome{StaffSpoke: true, Agreed: true}, nil
}

type loadCaller struct{ calls atomic.Int32 }

func (*loadCaller) Parse(_ context.Context, s string) (*entity.ParsedCall, error) {
	for _, c := range loadCases {
		if s == c.text && c.action != entity.Other {
			return &entity.ParsedCall{PhoneNumber: "70000000000", Organization: "Пушкин", Context: s}, nil
		}
	}
	return nil, nil
}

func (c *loadCaller) StartCall(_ context.Context, key, number, details string, _ bool) (string, <-chan entity.CallEvent, func(string, string) error, error) {
	c.calls.Add(1)
	events := make(chan entity.CallEvent, 2)
	events <- entity.CallEvent{Type: "yandex.input_transcript", Payload: []byte(`{"text":"Бронь подтверждаю"}`)}
	events <- entity.CallEvent{Type: "call.ended", Payload: []byte(`{"reason":"farewell"}`)}
	close(events)
	return key, events, nil, nil
}

type loadReply struct {
	text string
	data map[string]string
}

type loadTelegram struct {
	mu      sync.Mutex
	replies map[int64][]loadReply
	notices map[int64]loadReply
	bad     atomic.Int32
}

func (s *loadTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch filepath.Base(r.URL.Path) {
	case "getMe":
		fmt.Fprint(w, `{"ok":true,"result":{"id":987,"is_bot":true,"first_name":"test","username":"loadbot"}}`)
	case "setMyCommands", "answerCallbackQuery":
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	case "sendMessage", "editMessageText":
		var req map[string]any
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			s.bad.Add(1)
			return
		}
		uid, err := strconv.ParseInt(fmt.Sprint(req["chat_id"]), 10, 64)
		if err != nil {
			s.bad.Add(1)
			return
		}
		reply := loadReply{text: fmt.Sprint(req["text"]), data: map[string]string{}}
		if kb, ok := req["reply_markup"]; ok {
			var markup struct {
				Rows [][]struct {
					Data string `json:"callback_data"`
				} `json:"inline_keyboard"`
			}
			if err := json.Unmarshal([]byte(fmt.Sprint(kb)), &markup); err != nil {
				s.bad.Add(1)
			}
			for _, row := range markup.Rows {
				for _, button := range row {
					key, _, _ := strings.Cut(strings.TrimPrefix(button.Data, "\f"), "|")
					reply.data[key] = button.Data
				}
			}
		}
		s.mu.Lock()
		if strings.HasPrefix(reply.text, "Запомнил:") {
			s.notices[uid] = reply
		} else {
			s.replies[uid] = append(s.replies[uid], reply)
		}
		s.mu.Unlock()
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":77,"chat":{"type":"private","id":%d}}}`, uid)
	default:
		s.bad.Add(1)
		http.Error(w, "unknown Telegram method", 404)
	}
}

func (s *loadTelegram) last(uid int64) (loadReply, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.replies[uid]
	if len(v) == 0 {
		return loadReply{}, 0
	}
	return v[len(v)-1], len(v)
}

func (s *loadTelegram) notice(uid int64) loadReply {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notices[uid]
}

type loadHarness struct {
	h      *Handler
	tg     *tele.Bot
	api    *loadTelegram
	model  *loadModel
	caller *loadCaller
}

func loadSetup(t *testing.T, enabled, live bool, debounce time.Duration) *loadHarness {
	t.Helper()
	l := &loadHarness{model: &loadModel{}, caller: &loadCaller{}, api: &loadTelegram{replies: map[int64][]loadReply{}, notices: map[int64]loadReply{}}}
	if live && enabled {
		if os.Getenv("LLM_TOTAL_LIMIT") == "" || os.Getenv("LLM_STATE_DIR") == "" {
			t.Fatal("live load requires a dedicated capped LLM allowance")
		}
		c, err := llm.NewClient(llm.Config{APIKey: os.Getenv("YC_API_KEY"), FolderID: os.Getenv("YC_FOLDER_ID"), ModelURI: os.Getenv("LLM_MODEL_URI"), EmbModelURI: os.Getenv("EMB_MODEL_URI"), Timeout: 5 * time.Second})
		if err != nil {
			t.Fatal("invalid live AI configuration")
		}
		l.model.live = c
	}
	srv := httptest.NewServer(l.api)
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Timeout = 5 * time.Second
	var err error
	l.tg, err = tele.NewBot(tele.Settings{URL: srv.URL, Token: "load", Client: client, Synchronous: true, OnError: func(error, tele.Context) { l.api.bad.Add(1) }})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{MemoryEnabled: enabled, Shards: 4, Queue: 256, Debounce: debounce, Threshold: .9, YDBTimeout: 2 * time.Second}
	ctx, cancel := context.WithCancel(t.Context())
	l.h = NewHandler(ctx, cfg, memorytest.New(), l.caller, l.model)
	l.h.Register(l.tg)
	t.Cleanup(func() { cancel(); l.h.Wait() })
	return l
}

func (l *loadHarness) register(t *testing.T, id int64, seed bool) {
	ctx := t.Context()
	if err := l.h.store.Users.Save(ctx, entity.User{UserID: id, Name: "Тест", Phone: "70000000000"}); err != nil {
		t.Fatal(err)
	}
	if !seed {
		return
	}
	now := time.Now()
	b := entity.Booking{ID: "seed", UserID: id, Status: "confirmed", UserName: "Тест", CreatedAt: now, StartedAt: now,
		BookingDraft: entity.BookingDraft{Restaurant: "Пушкин", RestaurantNorm: usecase.NormKey("Пушкин"), Phone: "70000000000", Guests: 2, StartsAt: now.Add(24 * time.Hour)}}
	h := entity.BookingChange{ID: "first", BookingID: b.ID, UserID: id, Action: "created", CreatedAt: now}
	if err := l.h.store.Bookings.Create(ctx, &b, &h); err != nil {
		t.Fatal(err)
	}
}

func (l *loadHarness) send(id int64, seq int, text string) {
	msg := &tele.Message{ID: seq, Sender: &tele.User{ID: id}, Chat: &tele.Chat{Type: tele.ChatPrivate, ID: id}, Text: text}
	l.tg.ProcessUpdate(tele.Update{ID: seq, Message: msg})
}

func (l *loadHarness) press(t *testing.T, id int64, data string) {
	t.Helper()
	if data == "" {
		t.Fatal("Telegram reply has no required button")
	}
	msg := &tele.Message{ID: 77, Sender: l.tg.Me, Chat: &tele.Chat{Type: tele.ChatPrivate, ID: id}}
	l.tg.ProcessUpdate(tele.Update{Callback: &tele.Callback{ID: "cb", Sender: &tele.User{ID: id}, Message: msg, Data: data}})
}

func (l *loadHarness) events(t *testing.T) []entity.Event {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := l.h.events.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return memorytest.Events(l.h.store)
}

func loadUntil(t *testing.T, timeout time.Duration, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for background work")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func loadExport(t *testing.T, name string, events []entity.Event) {
	t.Helper()
	dir := os.Getenv("CONCIERGE_LOAD_EXPORT")
	if dir == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, name+".jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := json.NewEncoder(f)
	for _, e := range events {
		if err := out.Encode(map[string]any{"event_id": e.ID, "ts": e.TS, "user_key": fmt.Sprintf("synthetic:%d", e.UserID),
			"event_type": e.Type, "task_id": e.TaskID, "task_type": e.TaskType, "booking_id": e.BookingID, "attrs": e.Attrs}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTC30MetricsFlow(t *testing.T) {
	l := loadSetup(t, true, false, 5*time.Millisecond)
	const id int64 = 101
	l.register(t, id, false)
	l.send(id, 1, loadPreference)
	loadUntil(t, 3*time.Second, func() bool { return l.api.notice(id).data["pf"] != "" })
	// Removing a single preference and abandoning this preview must not
	// change future tasks, the daily counter or the metric denominator.
	l.send(id, 2, loadCases[0].text)
	preview, _ := l.api.last(id)
	l.press(t, id, preview.data["px"])
	preview, _ = l.api.last(id)
	if strings.Contains(preview.text, "тихий зал") {
		t.Fatal("excluded fact still shown")
	}
	l.press(t, id, preview.data["cx"])
	for i, c := range []int{0, 2} {
		l.send(id, 3+i, loadCases[c].text)
		r, _ := l.api.last(id)
		if i == 0 && !strings.Contains(r.text, "тихий зал") {
			t.Fatal("preference not shown")
		}
		l.press(t, id, r.data["cf"])
		s := l.h.session(id)
		loadUntil(t, 3*time.Second, func() bool { s.Lock(); defer s.Unlock(); return s.call == nil })
	}
	l.press(t, id, l.api.notice(id).data["pf"])
	l.send(id, 5, "/forget")
	r, _ := l.api.last(id)
	l.press(t, id, r.data["fa"])
	events := l.events(t)
	loadExport(t, "flow", events)
	var order []string
	counts := map[string]int{}
	for _, e := range events {
		if e.UserID == id || e.TS.IsZero() || e.ID == "" {
			t.Fatal("unredacted or incomplete event")
		}
		counts[e.Type]++
		if e.Type == "response_latency_ms" && e.Attrs["kind"] != "other" && e.Attrs["kind"] != "confirmation_screen" {
			t.Fatal("untyped latency")
		}
		if e.Type == "llm_call" && e.Attrs["purpose"] == nil {
			t.Fatal("missing model purpose")
		}
		if e.Type == "call_result" && e.Attrs["agreed"] != true {
			t.Fatal("missing restaurant agreement")
		}
		if e.TaskType == entity.Reschedule && slices.Contains([]string{"message_received", "task_started", "task_confirmed", "call_started", "call_result"}, e.Type) {
			if e.TaskID == "" || e.BookingID == "" {
				t.Fatalf("missing linkage: %s", e.Type)
			}
			order = append(order, e.Type)
		}
	}
	if !slices.Equal(order, []string{"message_received", "task_started", "task_confirmed", "call_started", "call_result"}) {
		t.Fatalf("reschedule sequence: %v", order)
	}
	for _, name := range []string{"memory_cleared", "preference_saved", "preference_applied", "preference_excluded", "preference_forgotten", "button_pressed", "llm_call", "response_latency_ms"} {
		if counts[name] == 0 {
			t.Errorf("missing event %s", name)
		}
	}
	if l.api.bad.Load() != 0 || l.caller.calls.Load() != 2 || counts["call_result"] != 2 {
		t.Fatal("incomplete Telegram/caller flow")
	}
	t.Logf("TC-30 synthetic event counts: %v", counts)
}

type loadSample struct {
	duration time.Duration
	confirm  bool
}

func loadPercentile(sample []time.Duration) time.Duration {
	if len(sample) == 0 {
		return 0
	}
	slices.Sort(sample)
	return sample[(95*len(sample)+99)/100-1]
}

func loadRun(t *testing.T, enabled, live bool) time.Duration {
	const chats = 20
	l := loadSetup(t, enabled, live, 2*time.Second)
	var ready, workers sync.WaitGroup
	start := make(chan struct{})
	samples := make(chan loadSample, chats*len(loadCases))
	var wrong atomic.Int32
	for i := range chats {
		id := int64(100 + i)
		l.register(t, id, true)
		ready.Add(1)
		workers.Go(func() {
			ready.Done()
			<-start
			for j := range loadCases {
				// Keep requests coming past the real two-second extraction debounce.
				// The inter-message pause does not count towards response latency.
				if j > 0 {
					time.Sleep(250 * time.Millisecond)
				}
				// Rotate to exercise all task types concurrently, with identical inputs in both arms.
				c := loadCases[(i+j)%len(loadCases)]
				_, before := l.api.last(id)
				begin := time.Now()
				l.send(id, 1000*i+j+1, c.text)
				elapsed := time.Since(begin)
				reply, n := l.api.last(id)
				confirm := reply.data["cf"] != ""
				// A fallback "call?" button is not a successful recognition of
				// a reschedule, cancellation, repeat or new booking.
				wrongAction := false
				if enabled && confirm {
					session := l.h.session(id)
					session.Lock()
					wrongAction = session.Task == nil || session.Task.Type != c.action
					session.Unlock()
				}
				if wrongAction || n != before+1 || reply.text == "" || reply.text == usecase.Unavailable || confirm != (c.action != entity.Other) {
					wrong.Add(1)
				}
				samples <- loadSample{elapsed, confirm}
			}
		})
	}
	ready.Wait()
	close(start)
	workers.Wait()
	if enabled && l.model.extracts.Load() == 0 {
		t.Error("foreground workload finished before any background extraction")
	}
	close(samples)
	var confirmation, other []time.Duration
	for s := range samples {
		if s.confirm {
			confirmation = append(confirmation, s.duration)
		} else {
			other = append(other, s.duration)
		}
	}
	confP95, otherP95 := loadPercentile(confirmation), loadPercentile(other)
	t.Logf("TC-31 live_model=%t memory=%t 20x10 Telegram HTTP: confirmation n=%d p95=%v other n=%d p95=%v unexpected=%d HTTP errors=%d", live, enabled, len(confirmation), confP95, len(other), otherP95, wrong.Load(), l.api.bad.Load())
	if wrong.Load() != 0 || l.api.bad.Load() != 0 || len(confirmation) != 120 || len(other) != 80 || l.caller.calls.Load() != 0 {
		t.Error("wrong replies, unconfirmed call or incomplete sample")
	}
	if confP95 > 3*time.Second {
		t.Error("confirmation p95 above 3 seconds")
	}
	if enabled {
		// Flush only after all extractor batches finish. Never count an empty
		// queue as successful coverage of 200 requests.
		deadline := time.Now().Add(10 * time.Second)
		if live {
			deadline = time.Now().Add(3 * time.Minute)
		}
		for time.Now().Before(deadline) {
			if l.model.inputs.Load() == 200 {
				events := l.events(t)
				saved, finished := 0, 0
				for _, e := range events {
					if e.Type == "preference_saved" {
						saved++
					}
					if e.Type == "llm_call" && e.Attrs["kind"] == "completion" && e.Attrs["purpose"] == "memory" {
						finished += e.Attrs["messages"].(int)
					}
				}
				if finished == 200 && (saved == 20 || l.model.failed.Load() > 0) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	events := l.events(t)
	name := "baseline"
	if enabled {
		name = "memory"
	}
	loadExport(t, name, events)
	keys := map[string]bool{}
	var latency, screen, messages, parsed, completion, embedding, saved, failed int
	for _, e := range events {
		switch e.Type {
		case "extractor_failed", "extractor_dropped":
			failed++
		case "message_received":
			messages++
		case "response_latency_ms":
			latency++
			if e.Attrs["kind"] == "confirmation_screen" {
				screen++
			}
		case "preference_saved":
			saved++
		case "llm_call":
			if e.Attrs["purpose"] == "parse" {
				parsed++
			}
			if e.Attrs["purpose"] != "memory" {
				continue
			}
			if e.Attrs["kind"] == "embedding" {
				embedding++
				continue
			}
			completion++
			batch, ok := e.Attrs["message_keys"].([]string)
			if !ok || len(batch) == 0 || e.Attrs["messages"] != len(batch) {
				t.Fatal("unlinked extractor batch")
			}
			for _, key := range batch {
				if key == "" || keys[key] {
					t.Error("same input submitted to multiple background completions")
				}
				keys[key] = true
			}
		}
	}
	t.Logf("TC-36 memory=%t messages=%d indexed_inputs=%d parse=%d extractor_calls=%d embeddings=%d saved=%d AI_errors=%d failed_or_dropped=%d", enabled, messages, len(keys), l.model.parses.Load(), completion, embedding, saved, l.model.failed.Load(), failed)
	if messages != 200 || latency != 200 || screen != len(confirmation) || failed != 0 || l.model.failed.Load() != 0 || parsed != int(l.model.parses.Load()) || completion != int(l.model.extracts.Load()) || embedding != int(l.model.embeds.Load()) {
		t.Error("event coverage or model error")
	}
	if enabled {
		if len(keys) != 200 || l.model.inputs.Load() != 200 || parsed > 200 || saved != 20 || completion > 200 || completion == 0 {
			t.Error("incomplete extraction, unexpected persisted facts or budget exceeded")
		}
	} else if l.model.parses.Load()+l.model.inputs.Load()+l.model.embeds.Load() != 0 {
		t.Error("model called in disabled arm")
	}
	return otherP95
}

func TestTC31And36TelegramLoad(t *testing.T) {
	live := os.Getenv("CONCIERGE_LOAD_LIVE") == "yandex"
	baseline := loadRun(t, false, false)
	on := loadRun(t, true, live)
	t.Logf("TC-31 other p95 difference=%v", on-baseline)
	if on-baseline > 300*time.Millisecond {
		t.Error("other p95 increased by over 300 ms")
	}
}
