package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/usecase"
)

func testClient(t *testing.T, response func(object) any) *Client {
	t.Helper()
	t.Setenv("LLM_TOTAL_LIMIT", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("x-data-logging-enabled") != "false" || r.Header.Get("x-folder-id") != "test" || r.URL.Path != "/v1/chat/completions" {
			t.Error("request credentials, logging or endpoint do not match")
		}
		var req object
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid request")
			return
		}
		v := response(req)
		if v == nil {
			http.Error(w, "secret text", 429)
			return
		}
		data, _ := json.Marshal(v)
		json.NewEncoder(w).Encode(object{"choices": []object{{"finish_reason": "stop", "message": object{"content": string(data)}}}})
	}))
	t.Cleanup(server.Close)
	c, e := NewClient(Config{FolderID: "test", APIKey: "key", BaseURL: server.URL + "/v1"})
	if e != nil {
		t.Fatal(e)
	}
	return c
}

func TestGrounding(t *testing.T) {
	for _, r := range []struct {
		text                                 string
		kind                                 entity.TaskType
		date, clock, venue, newDate, newTime string
	}{
		{"Отмени завтрашнюю бронь", entity.Cancel, "tomorrow", "", "", "", ""},
		{"Отмени в кафе на 8 января в 9:15", entity.Cancel, "d:08.01", "09:15", "cafe", "", ""},
		{"Перенеси встречу в ресторане на час позже", entity.Reschedule, "", "", "restaurant", "", ""},
		{"Перенеси запись с четверга на субботу", entity.Reschedule, "wd:4", "", "", "wd:6", ""},
		{"Перенеси бронь с 17:00 на 19:00", entity.Reschedule, "", "17:00", "", "", "19:00"},
		{"Перенеси бронь в баре на пятницу", entity.Reschedule, "", "", "bar", "wd:5", ""},
		{"Отмени бронь в Лире", entity.Cancel, "", "", "", "", ""},
		{"Отмени прошлую бронь на 02.03.2025", entity.Cancel, "2025-03-02", "", "", "", ""},
	} {
		got := usecase.Intent{Type: r.kind, VenueType: "cafe", SearchDate: "today", SearchTime: "12:00"}
		groundFeatures(&got, r.text)
		if got.SearchDate != r.date || got.SearchTime != r.clock || got.VenueType != r.venue || got.NewDate != r.newDate || got.NewTime != r.newTime {
			t.Errorf("%q: %+v", r.text, got)
		}
	}
}
func TestOutcomeRequiresEvidence(t *testing.T) {
	for _, r := range []struct {
		said, evidence string
		agreed         bool
	}{
		{"Стол свободен", "Стол свободен", false},
		{"Нужно проверить.", "Бронь подтверждена", false},
		{"Бронь подтверждена!", "бронь подтверждена", true},
		{"Да", "", false},
	} {
		c := testClient(t, func(object) any {
			return object{"staff_spoke": true, "agreed": true, "refused": false, "summary": "Тест", "reason": "", "evidence": r.evidence}
		})
		got, err := c.Judge(t.Context(), entity.NewBooking, []usecase.TranscriptEntry{{Role: usecase.RoleAgent, Text: "Бронь подтверждена"}, {Role: usecase.RoleCallee, Text: r.said}})
		if err != nil || got.Agreed != r.agreed {
			t.Errorf("%q: %v %v", r.said, err, got)
		}
	}
}
func TestNoRetriesOrProviderDataOnError(t *testing.T) {
	var n atomic.Int32
	c := testClient(t, func(object) any { n.Add(1); return nil })
	_, err := c.Extract(t.Context(), []usecase.UserMessage{{MessageID: 2, Text: "Личные данные"}}, nil)
	if n.Load() != 1 || err == nil || err.Error() != "AI HTTP 429" {
		t.Fatal("request was retried or provider data was exposed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.Parse(ctx, "Проверка", time.Now())
	if !errors.Is(err, context.Canceled) || n.Load() != 1 {
		t.Fatal("cancelled input reached provider")
	}
}
func TestSafeEndpointAndSchema(t *testing.T) {
	for _, url := range []string{"http://cloud.invalid", "https://name:password@cloud.invalid", "https://host/l?password=123"} {
		if _, err := NewClient(Config{APIKey: "x", FolderID: "test", BaseURL: url}); err == nil {
			t.Fatal("insecure endpoint")
		}
	}
	c := testClient(t, func(req object) any {
		if req["reasoning_effort"] != "none" || req["max_tokens"] != float64(400) {
			t.Error("unexpected interactive configuration")
		}
		return object{"intent": "cancel"}
	})
	c.cfg.ModelURI = "gpt://test/qwen3.6-35b-a3b"
	if _, err := c.Parse(t.Context(), "Отмени бронь", time.Now()); !errors.Is(err, errInvalid) {
		t.Fatal("incomplete schema passed")
	}
}
func TestPreferenceProvenance(t *testing.T) {
	c := testClient(t, func(req object) any {
		raw, _ := json.Marshal(req)
		if strings.Contains(string(raw), "private quote") {
			t.Error("source quote sent to provider")
		}
		var facts []usecase.ExtractedFact
		for _, id := range []int{1, 2, 3} {
			facts = append(facts, usecase.ExtractedFact{SourceMessageID: id, Category: entity.Hall, Value: "тихий зал", ValueNormalized: "тихий зал", Permanence: "permanent", Subject: "self", Evidence: "люблю тихий зал"})
		}
		return object{"facts": facts}
	})
	got, err := c.Extract(t.Context(), []usecase.UserMessage{{MessageID: 1, Text: "Я люблю тихий зал"}, {MessageID: 2, Text: "Только в этот раз люблю тихий зал"}}, []entity.Preference{{SourceQuote: "private quote", IsActive: true, Category: entity.Time, Value: "18:00"}})
	if err != nil || len(got) != 1 || got[0].SourceMessageID != 1 {
		t.Fatal("unverified source or one-time value accepted")
	}
}
func TestAllowanceIsDurable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LLM_TOTAL_LIMIT", "5")
	t.Setenv("LLM_STATE_DIR", dir)
	a, err := newAllowance()
	if err != nil {
		t.Fatal(err)
	}
	var ok atomic.Int32
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			if a.reserve() == nil {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	b, err := newAllowance()
	if err != nil || ok.Load() != 5 || !errors.Is(b.reserve(), ErrLimit) {
		t.Fatal("quota overspent or reset")
	}
	if os.WriteFile(filepath.Join(dir, "ai-requests"), []byte("corrupt"), 0600) != nil {
		t.Fatal("fixture setup")
	}
	if _, err = newAllowance(); err == nil {
		t.Fatal("corrupt quota accepted")
	}
}
