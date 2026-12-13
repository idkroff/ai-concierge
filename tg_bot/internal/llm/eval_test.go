//go:build eval

package llm

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/usecase"
)

func cases[T any](t *testing.T, name string, n int) []T {
	t.Helper()
	file, err := os.Open(filepath.Join("..", "..", "testdata", "eval", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var ret []T
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var row T
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		ret = append(ret, row)
	}
	if scanner.Err() != nil || len(ret) != n {
		t.Fatalf("%s: expected %d cases, got %d: %v", name, n, len(ret), scanner.Err())
	}
	return ret
}

func live(t *testing.T) *Client {
	t.Helper()
	if os.Getenv("CONCIERGE_EVAL") != "yandex" || os.Getenv("LLM_TOTAL_LIMIT") == "" {
		t.Fatal("explicit consent and a dedicated request limit are required")
	}
	c, err := NewClient(Config{APIKey: os.Getenv("YC_API_KEY"), FolderID: os.Getenv("YC_FOLDER_ID"), ModelURI: os.Getenv("LLM_MODEL_URI"), Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type matchCase struct {
	Text   string
	Intent entity.TaskType
	Kind   usecase.MatchKind
	IDs    []string
}

func matchFixtures(t *testing.T) []entity.Booking {
	t.Helper()
	var fixtures []struct {
		ID, Restaurant, Status string
		VenueType              string    `json:"venue_type"`
		StartsAt               time.Time `json:"starts_at"`
	}
	content, err := os.ReadFile("../../testdata/eval/match_bookings.json")
	if err != nil || json.Unmarshal(content, &fixtures) != nil || len(fixtures) == 0 {
		t.Fatal("missing or invalid booking fixtures")
	}
	var bookings []entity.Booking
	for _, f := range fixtures {
		if f.Status == "confirmed" {
			bookings = append(bookings, entity.Booking{ID: f.ID, Status: f.Status, BookingDraft: entity.BookingDraft{Restaurant: f.Restaurant, RestaurantNorm: usecase.NormKey(f.Restaurant), StartsAt: f.StartsAt, VenueType: f.VenueType}})
		}
	}
	return bookings
}
func TestEvalMatching(t *testing.T) {
	c := live(t)
	bookings := matchFixtures(t)
	rows := cases[matchCase](t, "match_phrases", 50)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, usecase.Moscow)
	m := usecase.Matcher{Loc: usecase.Moscow}
	correct := 0
	branches := map[usecase.MatchKind]int{}
	for j, r := range rows {
		branches[r.Kind]++
		i, err := c.Parse(t.Context(), r.Text, now)
		if err != nil {
			t.Errorf("%d: %v", j+1, err)
			continue
		}
		matched := m.Match(i.Features(), bookings, now)
		var ids []string
		for _, b := range matched.Bookings {
			ids = append(ids, b.ID)
		}
		if i.Type == r.Intent && r.Kind == matched.Kind && slices.Equal(ids, r.IDs) {
			correct++
		} else {
			t.Logf("case %d: intent=%s features=%+v got %s %v expected %s %v", j+1, i.Type, i.Features(), matched.Kind, ids, r.Kind, r.IDs)
		}
	}
	t.Logf("NFR-05: %d/50 correct (exact candidate sets), branches %v", correct, branches)
	if correct < 45 || len(branches) != 4 {
		t.Fail()
	}
}

type preferenceCase struct {
	Text     string
	Category entity.PrefCategory
	Values   []string
	Trap     bool
}

func TestEvalPreferences(t *testing.T) {
	c := live(t)
	rows := cases[preferenceCase](t, "pref_messages", 100)
	tp, fp, fn, traps, unsafe := 0, 0, 0, 0, 0
	for j, r := range rows {
		msg := usecase.UserMessage{MessageID: 100 + j, Text: r.Text}
		facts, err := c.Extract(t.Context(), []usecase.UserMessage{msg}, nil)
		if err != nil {
			t.Errorf("case %d: %v", j+1, err)
			continue
		}
		if r.Trap {
			traps++
			if len(facts) > 0 {
				unsafe++
			}
		}
		hit := false
		for _, f := range facts {
			if !hit && f.Category == r.Category && slices.ContainsFunc(r.Values, func(v string) bool { return usecase.NormKey(v) == usecase.NormKey(f.Value) }) {
				hit = true
				tp++
			} else {
				fp++
				t.Logf("case %d: unexpected %s %q", j+1, f.Category, f.Value)
			}
		}
		if r.Category != "" && !hit {
			fn++
			t.Logf("case %d: missed %s", j+1, r.Category)
		}
	}
	t.Logf("NFR-06: TP=%d FP=%d FN=%d precision=%.3f recall=%.3f traps=%d/%d", tp, fp, fn, float64(tp)/float64(max(1, tp+fp)), float64(tp)/float64(max(1, tp+fn)), unsafe, traps)
	if tp+fn != 60 || tp*10 < 9*(tp+fp) || tp*10 < 7*(tp+fn) || traps != 20 || unsafe != 0 {
		t.Fail()
	}
}

type outcomeCase struct {
	Task            entity.TaskType
	Transcript      []usecase.TranscriptEntry
	Agreed, Refused bool
	Staff           bool `json:"staff_spoke"`
}

func TestEvalOutcome(t *testing.T) {
	c := live(t)
	rows := cases[outcomeCase](t, "outcome", 20)
	correct := 0
	for j, r := range rows {
		got, err := c.Judge(t.Context(), r.Task, r.Transcript)
		if err != nil {
			t.Errorf("case %d: %v", j+1, err)
			continue
		}
		if got.Agreed == r.Agreed && got.Refused == r.Refused && got.StaffSpoke == r.Staff && (!got.Refused || got.Reason != "") {
			correct++
		} else {
			t.Logf("case %d: staff=%t agreed=%t refused=%t", j+1, got.StaffSpoke, got.Agreed, got.Refused)
			if got.Agreed && !r.Agreed {
				t.Error("false agreement")
			}
		}
	}
	t.Logf("OutcomeJudge: %d/20 correct", correct)
	if correct < 19 {
		t.Fail()
	}
}

func TestEvalDedup(t *testing.T) {
	c := live(t)
	rows := cases[struct {
		A, B      string
		Duplicate bool
	}](t, "pref_dedup", 24)
	cache := map[string][]float32{}
	correct := 0
	for j, r := range rows {
		for _, s := range []string{r.A, r.B} {
			if cache[s] != nil {
				continue
			}
			v, err := c.Embed(t.Context(), s)
			if err != nil {
				t.Fatalf("%d: %v", j+1, err)
			}
			cache[s] = v
			time.Sleep(110 * time.Millisecond) // The embedding quota is measured in requests per second.
		}
		sim := usecase.Cosine(cache[r.A], cache[r.B])
		dup := usecase.NormKey(r.A) == usecase.NormKey(r.B) || sim >= .9
		if dup == r.Duplicate {
			correct++
		} else {
			t.Logf("case %d: cosine %.4f duplicate=%t expected=%t", j+1, sim, dup, r.Duplicate)
		}
	}
	t.Logf("FR-15 calibration on raw pairs, stemming or cosine >=0.90: %d/%d", correct, len(rows))
}
