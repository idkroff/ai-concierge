package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestSummaryNoFreeText(t *testing.T) {
	m := summary{Events: map[string]int{}}
	m.event("error")
	m.event("response.output_audio.delta")
	m.event("sensitive content")
	m.downlink.Add([]byte{0, 0, 1, 0, 0, 2, 0, 128})
	b := m.report(time.Now(), "sensitive number", errors.New("sensitive diagnostic"))
	if !json.Valid(b) || bytes.Contains(b, []byte("sensitive")) || m.Events["other"] != 1 || m.Events["response.output_audio.delta"] != 1 || m.FromAI.Nonzero != 3 || m.FromAI.Loud != 2 {
		t.Fatal(string(b))
	}
}
