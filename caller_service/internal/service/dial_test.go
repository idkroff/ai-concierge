package service

import (
	"encoding/json"
	"testing"
	"time"

	"concierge/internal/events"
	"concierge/pkg/asterisk"
)

func TestUnansweredPayloadAndLog(t *testing.T) {
	zero := uint8(0)
	for _, tc := range []struct {
		reason string
		cause  *uint8
	}{
		{"no_answer", &zero}, {"audiosocket_timeout", nil},
	} {
		m := summary{DialOutcome: asterisk.DialOutcome{DialStatus: "progress", HangupCause: tc.cause}}
		event := m.terminalEvent("test", tc.reason, nil)
		if event.Type != events.CallEnded {
			t.Fatal(event.Type)
		}
		for _, raw := range [][]byte{event.Payload, m.report(time.Now(), tc.reason, nil)} {
			var data map[string]any
			if e := json.Unmarshal(raw, &data); e != nil {
				t.Fatal(e)
			}
			cause, ok := data["hangup_cause"]
			if data["dial_status"] != "progress" || ok != (tc.cause != nil) || ok && cause != float64(0) {
				t.Fatalf("incorrect dial diagnostics %s", raw)
			}
			if data["reason"] != tc.reason && data["result"] != tc.reason {
				t.Fatalf("result changed %s", raw)
			}
		}
	}
}
