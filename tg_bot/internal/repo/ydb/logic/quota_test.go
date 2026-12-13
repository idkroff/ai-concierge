package logic

import (
	"testing"
	"time"
)

func TestMoscowDay(t *testing.T) {
	before := time.Date(2026, 12, 31, 20, 59, 59, 0, time.UTC)
	q := Quota{Date: before}
	if !q.Reserve(1, "old") || q.Reserve(1, "overflow") {
		t.Fatal("reserve limit")
	}
	if q.Today(before).Count != 1 {
		t.Fatal("early reset")
	}
	next := q.Today(before.Add(time.Second))
	if next.Count != 0 || len(next.Tokens) != 0 {
		t.Fatal("missing midnight reset")
	}
	if !next.Reserve(1, "new") || next.Release("old") || next.Count != 1 {
		t.Fatal("stale reservation crossed midnight")
	}
	if !next.Release("new") || next.Release("new") {
		t.Fatal("double refund")
	}
}
