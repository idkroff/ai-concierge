//go:build eval

package llm

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"tg_bot/internal/usecase"
)

// Count paid tokens from successful HTTP responses even if structured
// parsing fails. No messages, response bodies, or headers are recorded.
type metered struct {
	transport             http.RoundTripper
	input, output, cached int
}

func (m *metered) RoundTrip(req *http.Request) (*http.Response, error) {
	r, err := m.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	r.Body.Close()
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	var payload struct {
		Usage struct {
			In      int `json:"prompt_tokens"`
			Out     int `json:"completion_tokens"`
			Details struct {
				Cached int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		}
	}
	if json.Unmarshal(data, &payload) == nil {
		m.input += payload.Usage.In
		m.output += payload.Usage.Out
		m.cached += payload.Usage.Details.Cached
	}
	return r, nil
}

// A fixed short comparison, separate from the complete acceptance sets.
// Every model receives exactly the same synthetic tasks and token ceiling.
func TestCompareModels(t *testing.T) {
	if os.Getenv("CONFIRM_MODEL_COMPARISON") != "synthetic-only" {
		t.Fatal("requires explicit comparison opt-in")
	}
	m := usecase.Matcher{Loc: usecase.Moscow}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, usecase.Moscow)
	bookings := matchFixtures(t)
	intents := cases[matchCase](t, "match_phrases", 50)
	prefs := cases[preferenceCase](t, "pref_messages", 100)
	outcomes := cases[outcomeCase](t, "outcome", 20)
	for _, model := range []string{"aliceai-llm-flash", "aliceai-llm", "qwen3.6-35b-a3b", "deepseek-v4.1-flash", "glm-5.4", "yandexgpt-5.1", "yandexgpt-5-pro"} {
		t.Run(model, func(t *testing.T) {
			t.Setenv("LLM_MODEL_URI", "gpt://"+os.Getenv("YC_FOLDER_ID")+"/"+model)
			t.Setenv("LLM_MEMORY_MODEL_URI", os.Getenv("LLM_MODEL_URI"))
			c := live(t)
			meter := &metered{transport: c.http.Transport}
			c.http.Transport = meter
			var durations []time.Duration
			var matches, extract, judged, errors, falseAgreements, unsafe int
			record := func(start time.Time, err error) bool {
				durations = append(durations, time.Since(start))
				if err != nil {
					errors++
					t.Logf("case %d: %s", len(durations), err)
					return false
				}
				return true
			}
			for _, n := range []int{1, 2, 3, 7, 11, 15, 23, 37} {
				r := intents[n-1]
				start := time.Now()
				i, err := c.Parse(t.Context(), r.Text, now)
				if !record(start, err) {
					continue
				}
				result := m.Match(i.Features(), bookings, now)
				var ids []string
				for _, b := range result.Bookings {
					ids = append(ids, b.ID)
				}
				if i.Type == r.Intent && r.Kind == result.Kind && slices.Equal(ids, r.IDs) {
					matches++
				}
			}
			for _, n := range []int{3, 5, 6, 13, 15, 17, 79, 83} {
				r := prefs[n-1]
				start := time.Now()
				facts, err := c.Extract(t.Context(), []usecase.UserMessage{{MessageID: n, Text: r.Text}}, nil)
				if !record(start, err) {
					continue
				}
				if r.Trap && len(facts) > 0 {
					unsafe++
				}
				if len(facts) == 0 && r.Category == "" || len(facts) == 1 && facts[0].Category == r.Category && slices.ContainsFunc(r.Values, func(v string) bool { return usecase.NormKey(v) == usecase.NormKey(facts[0].Value) }) {
					extract++
				}
			}
			for _, n := range []int{1, 2, 3, 4, 6, 10, 13, 18} {
				r := outcomes[n-1]
				start := time.Now()
				got, err := c.Judge(t.Context(), r.Task, r.Transcript)
				if !record(start, err) {
					continue
				}
				if got.Agreed && !r.Agreed {
					falseAgreements++
				}
				if got.Agreed == r.Agreed && got.Refused == r.Refused && got.StaffSpoke == r.Staff && (!got.Refused || got.Reason != "") {
					judged++
				}
			}
			slices.Sort(durations)
			t.Logf("MODEL %s match=%d/8 prefs=%d/8 outcomes=%d/8 false_agreements=%d unsafe=%d errors=%d p50=%dms p95=%dms input=%d cached=%d output=%d", model, matches, extract, judged, falseAgreements, unsafe, errors, durations[11].Milliseconds(), durations[22].Milliseconds(), meter.input, meter.cached, meter.output)
			if len(durations) != 24 || errors > 0 {
				t.Fail()
			}
		})
	}
}
