package asterisk

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"concierge/internal/budget"
)

func TestDialWindow(t *testing.T) {
	start := time.Now()
	for _, tc := range []struct {
		number                                string
		limit, remaining, wantDial, wantReady int
	}{
		{"74950000000", 120, 110, 45, 50},
		{"74950000000", 40, 110, 40, 40},
		{"74950000000", 120, 16, 16, 16},
		{"74950000000", 120, 47, 45, 47},
		{budget.TestNumber, 120, 110, 25, 30},
		{budget.ProbeNumber, 120, 110, 25, 30},
		{budget.ProbeNumber, 20, 110, 20, 20},
	} {
		ctx, cancel := context.WithDeadline(t.Context(), start.Add(time.Duration(tc.remaining)*time.Second))
		ms, deadline := dialWindow(ctx, tc.number, tc.limit, start)
		cancel()
		if ms != int64(tc.wantDial*1000) || deadline.Sub(start) != time.Duration(tc.wantReady)*time.Second {
			t.Fatalf("%+v => %d ms, %s", tc, ms, deadline.Sub(start))
		}
	}
}

func TestCarrierProgressIsNotRinging(t *testing.T) {
	// Synthetic AMI sequence. Progress / no Ringing / no Up / Hangup(0).
	const sequence = "Event: DialState\r\nDestUniqueid: a\r\nDestChannel: PJSIP/zvonok-a\r\nDialStatus: PROGRESS\r\n\r\n" +
		"Event: OriginateResponse\r\nActionID: a\r\nResponse: Failure\r\nReason: 0\r\n\r\n" +
		"Event: Hangup\r\nUniqueid: a\r\nCause: 0\r\nCause-txt: private data\r\n\r\n"
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	done := make(chan struct{})
	s := &Session{ID: "a", ami: left, stop: func() { close(done) }}
	go s.readAMI(bufio.NewReader(left))
	right.SetWriteDeadline(time.Now().Add(time.Second))
	if _, e := right.Write([]byte(sequence)); e != nil {
		t.Fatal(e)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reader stuck")
	}
	result, _ := json.Marshal(s.DialOutcome())
	if string(result) != `{"dial_status":"progress","hangup_cause":0}` {
		t.Fatalf("unexpected metadata %s", result)
	}
}

func TestDialStatusAllowlist(t *testing.T) {
	for _, tc := range []struct {
		state, cause, status string
		present              bool
	}{
		{"NOANSWER", "", "unknown", false}, {"PROGRESS", "0", "progress", true}, {"RINGING", "19", "ringing", true},
		{"PROGRESS", "17", "busy", true}, {"RINGING", "21", "rejected", true}, {"PROGRESS", "20", "unavailable", true},
		{"BUSY", "0", "busy", true}, {"CHANUNAVAIL", "0", "unavailable", true}, {"CONGESTION", "0", "unavailable", true},
		{"REJECTED", "", "rejected", false}, {"500 sensitive", "-1", "unknown", false}, {"secret", "74950000000", "unknown", false},
		{"PROGRESS", "21 private", "progress", false},
	} {
		s := &Session{ID: "a"}
		s.observe(map[string]string{"event": "DialEnd", "destuniqueid": "a", "dialstatus": tc.state})
		s.observe(map[string]string{"event": "Hangup", "uniqueid": "a", "cause": tc.cause})
		result := s.DialOutcome()
		if result.DialStatus != tc.status || (result.HangupCause != nil) != tc.present {
			t.Errorf("%+v => %+v", tc, result)
		}
	}
}

func TestConcurrentAMICorrelation(t *testing.T) {
	// Every AMI login sees the same stream. A dial event refers to the
	// destination leg; Newstate and Hangup refer to the current channel.
	a, b := &Session{ID: "a"}, &Session{ID: "b"}
	stream := []map[string]string{
		{"event": "DialState", "uniqueid": "a", "destuniqueid": "b", "destchannel": "PJSIP/b", "dialstatus": "RINGING"},
		{"event": "DialState", "uniqueid": "b", "destuniqueid": "a", "destchannel": "PJSIP/a", "dialstatus": "PROGRESS"},
		{"event": "Newstate", "uniqueid": "b", "channelstatedesc": "Ringing"},
		{"event": "DialState", "uniqueid": "b", "dialstatus": "PROGRESS"},
		{"event": "DialState", "destuniqueid": "a", "actionid": "other", "dialstatus": "BUSY"},
		{"event": "DialState", "destuniqueid": "unrelated", "dialstatus": "BUSY"},
		{"event": "Hangup", "uniqueid": "other", "cause": "21"},
	}
	var wg sync.WaitGroup
	for _, s := range []*Session{a, b} {
		wg.Go(func() {
			for _, m := range stream {
				if s.observe(m) {
					t.Error("wrong terminal event")
				}
			}
		})
		wg.Go(func() {
			for range 100 {
				s.DialOutcome()
			}
		})
	}
	wg.Wait()
	if a.channel != "PJSIP/a" || b.channel != "PJSIP/b" || a.DialOutcome().DialStatus != "progress" || b.DialOutcome().DialStatus != "ringing" {
		t.Fatal("crossed legs or lost ringing state")
	}
	for _, s := range []*Session{a, b} {
		if s.observe(map[string]string{"event": "OriginateResponse", "actionid": "other", "response": "Failure"}) {
			t.Fatal("foreign action terminated session")
		}
		if !s.observe(map[string]string{"event": "OriginateResponse", "actionid": s.ID, "response": "Failure"}) {
			t.Fatal("matching failure missed")
		}
	}
	for _, raw := range []string{"Event: Hangup\r\nUniqueid: a\r\nCause: 17", "Event: Hangup\r\nUniqueid: b\r\nCause: 21"} {
		m, e := message(bufio.NewReader(strings.NewReader(fmt.Sprintf("%s\r\n\r\n", raw))))
		if e != nil {
			t.Fatal(e)
		}
		if a.observe(m) == b.observe(m) {
			t.Fatal("hangup must match exactly one leg")
		}
	}
	if a.DialOutcome().DialStatus != "busy" || b.DialOutcome().DialStatus != "rejected" {
		t.Fatal("causes crossed")
	}
}
