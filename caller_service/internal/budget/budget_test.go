package budget

import (
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

func TestPersistAndDenyDuplicates(t *testing.T) {
	cfg := Limits{Dir: t.TempDir(), Numbers: TestNumber, DailyCalls: 10, DailyParses: 10, TotalCalls: 4, TotalParses: 1, TotalSearches: 1, TotalSeconds: 120, MaxSeconds: 120, Concurrency: 4}
	g, e := Open(cfg)
	if e != nil {
		t.Fatal(e)
	}
	if x, e := Open(cfg); e == nil {
		x.Close()
		t.Fatal("second writer permitted")
	}
	if _, e := g.Reserve("attempt-a", "79999999999"); !errors.Is(e, ErrDenied) {
		t.Fatal(e)
	}
	if g.Search() != nil || g.Parse() != nil {
		t.Fatal("first charge failed")
	}
	var n atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			release, e := g.Reserve("attempt-a", TestNumber)
			if e == nil {
				n.Add(1)
				release()
			}
		})
	}
	wg.Wait()
	if n.Load() != 1 {
		t.Fatalf("reserved %d", n.Load())
	}
	g.Close()
	g, e = Open(cfg)
	if e != nil {
		t.Fatal(e)
	}
	if g.Search() == nil || g.Parse() == nil {
		t.Fatal("lost counters")
	}
	if _, e = g.Reserve("attempt-b", TestNumber); !errors.Is(e, ErrDenied) {
		t.Fatal("exceeded seconds")
	}
	g.Close()
	cfg.TotalSeconds = 600
	g, e = Open(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer g.Close()
	if _, e = g.Reserve("attempt-a", TestNumber); !errors.Is(e, ErrDenied) {
		t.Fatal("duplicate accepted")
	}
	if e = os.WriteFile(g.path(), []byte("broken"), 0600); e != nil {
		t.Fatal(e)
	}
	if g.Parse() == nil {
		t.Fatal("invalid ledger accepted")
	}
}
func TestStrictModes(t *testing.T) {
	t.Setenv("SIP_ENABLED", "false")
	t.Setenv("SIP_PROBE_ENABLED", "false")
	t.Setenv("CALL_ALLOWED_NUMBERS", "*")
	if _, e := FromEnv(); e == nil {
		t.Fatal("accepted wildcard in local mode")
	}
	t.Setenv("CALL_ALLOWED_NUMBERS", TestNumber)
	if _, e := FromEnv(); e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"00000000000", "70000000002", "7abcdefghi1", "84955555555", "79999999999\r\nAction: Ping"} {
		if ValidNumber(s) {
			t.Fatal("unexpected number")
		}
	}
}

func TestWildcardCannotEnableProbe(t *testing.T) {
	t.Setenv("SIP_ENABLED", "true")
	t.Setenv("SIP_PROBE_ENABLED", "false")
	t.Setenv("CALL_ALLOWED_NUMBERS", "*")
	t.Setenv("CALL_STATE_DIR", t.TempDir())
	cfg, e := FromEnv()
	if e != nil {
		t.Fatal(e)
	}
	g, e := Open(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer g.Close()
	if _, e = g.Reserve("probe-123", ProbeNumber); !errors.Is(e, ErrDenied) {
		t.Fatal("probe activated by wildcard")
	}
}

func TestOneTestLineAtATime(t *testing.T) {
	cfg := Limits{Dir: t.TempDir(), Numbers: "*", Probe: true, Concurrency: 3, MaxSeconds: 120, TotalSeconds: 360, DailyCalls: 3, TotalCalls: 3}
	guard, e := Open(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer guard.Close()
	release, e := guard.Reserve("booking-1", TestNumber)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = guard.Reserve("booking-2", ProbeNumber); !errors.Is(e, ErrDenied) {
		t.Fatal("both tests admitted")
	}
	ordinary, e := guard.Reserve("booking-3", "74950000000")
	if e != nil {
		t.Fatal("ordinary call blocked", e)
	}
	ordinary()
	if _, e = guard.Reserve("booking-2", ProbeNumber); !errors.Is(e, ErrDenied) {
		t.Fatal("test lock released by another call")
	}
	release()
	probe, e := guard.Reserve("booking-2", ProbeNumber)
	if e != nil {
		t.Fatal("denied test had consumed budget", e)
	}
	defer probe()
}

func TestWildcardPreservesPilotLedger(t *testing.T) {
	t.Setenv("CALL_STATE_DIR", t.TempDir())
	t.Setenv("SIP_ENABLED", "true")
	t.Setenv("SIP_PROBE_ENABLED", "true")
	t.Setenv("CALL_ALLOWED_NUMBERS", TestNumber+","+ProbeNumber)
	t.Setenv("CALL_MAX_SECONDS", "60")
	t.Setenv("CALL_TOTAL_LIMIT", "3")
	t.Setenv("CALL_DAILY_LIMIT", "3")
	t.Setenv("REALTIME_TOTAL_SECONDS", "180")
	t.Setenv("PARSE_TOTAL_LIMIT", "1")
	t.Setenv("SEARCH_TOTAL_LIMIT", "1")
	open := func() *Guard {
		t.Helper()
		cfg, err := FromEnv()
		if err != nil {
			t.Fatal(err)
		}
		g, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := open()
	check := func(id, phone string, allowed bool) {
		t.Helper()
		release, err := g.Reserve(id, phone)
		if err == nil {
			release()
		}
		if allowed && err != nil || !allowed && !errors.Is(err, ErrDenied) {
			t.Fatalf("id=%q phone=%q allowed=%v err=%v", id, phone, allowed, err)
		}
	}
	const ordinary = "74950000000"
	check("ordinary-1", ordinary, false)
	check("loopback-1", TestNumber, true)
	check("sip-probe-1", ProbeNumber, true)
	if g.Parse() != nil || g.Search() != nil {
		t.Fatal("initial charges failed")
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CALL_ALLOWED_NUMBERS", "*")
	g = open()
	defer g.Close()
	check("", ordinary, false)
	check("loopback-1", ordinary, false)
	check("ordinary-1", "70000000002", false)
	check("ordinary-1", ordinary, true)
	check("ordinary-2", "79000000000", false)
	if !errors.Is(g.Parse(), ErrDenied) || !errors.Is(g.Search(), ErrDenied) {
		t.Fatal("parse/search limit reset on wildcard rollout")
	}
	state, err := g.load()
	if err != nil || len(state.IDs) != 3 || state.Seconds != 180 || state.AllParses != 1 || state.Searches != 1 {
		t.Fatalf("unexpected ledger: %v %v", state, err)
	}
}
