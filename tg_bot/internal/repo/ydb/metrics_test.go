package ydb

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"tg_bot/internal/repo/ydb/logic"

	"github.com/ydb-platform/ydb-go-sdk/v3/table/result"
)

type exportedEvent struct {
	ID      string          `json:"event_id"`
	TS      time.Time       `json:"ts"`
	User    string          `json:"user_key"`
	Type    string          `json:"event_type"`
	Task    string          `json:"task_id"`
	Kind    string          `json:"task_type"`
	Booking string          `json:"booking_id"`
	Attrs   json.RawMessage `json:"attrs"`
}

func TestMetricsExport(t *testing.T) {
	if os.Getenv("YDB_METRICS_FILE") == "" {
		t.Skip("no export requested")
	}
	parse := func(name string) time.Time {
		v, err := time.Parse(time.RFC3339, os.Getenv(name))
		must(t, err)
		return v
	}
	from, to := parse("YDB_METRICS_FROM"), parse("YDB_METRICS_TO")
	if !to.After(from) {
		t.Fatal("empty time interval")
	}
	ctx := t.Context()
	c, err := NewClient(ctx, os.Getenv("YDB_METRICS_DSN"), os.Getenv("YDB_METRICS_AUTH"))
	must(t, err)
	defer c.Close(ctx)
	f, err := os.OpenFile(os.Getenv("YDB_METRICS_FILE"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	must(t, err)
	defer f.Close()
	out := json.NewEncoder(f)
	anonymous := map[string]string{}
	last := ""
	total := 0
	for {
		p := args{"lo": timestamp(from), "hi": timestamp(to), "cursor": text(last)}
		rows, err := read(ctx, c, `SELECT event_id, ts, user_key, event_type, task_id, task_type, booking_id, attrs
    FROM events WHERE ts >= $lo AND ts < $hi AND event_id > $cursor
    ORDER BY event_id LIMIT 500;`, p, func(r result.Result) (e exportedEvent, err error) {
			var a []byte
			err = r.ScanWithDefaults(&e.ID, &e.TS, &e.User, &e.Type, &e.Task, &e.Kind, &e.Booking, &a)
			if err != nil {
				return e, err
			}
			var attrs map[string]any
			if len(a) > 0 {
				if err = json.Unmarshal(a, &attrs); err != nil {
					return e, err
				}
			}
			e.Attrs = attributes(attrs)
			if _, ok := anonymous[e.User]; !ok {
				anonymous[e.User] = "pilot:" + logic.ID()
			}
			e.User = anonymous[e.User]
			return e, nil
		})
		must(t, err)
		for _, e := range rows {
			must(t, out.Encode(e))
			last = e.ID
			total++
		}
		if len(rows) < 500 {
			break
		}
	}
	must(t, f.Sync())
	t.Logf("exported %d events without original user keys", total)
}
