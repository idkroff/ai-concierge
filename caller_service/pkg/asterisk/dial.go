package asterisk

import (
	"bufio"
	"context"
	"strconv"
	"strings"
	"time"

	"concierge/internal/budget"
)

// DialOutcome deliberately contains neither AMI identifiers nor free text.
// A nil cause means no valid numeric Cause was received. Zero is a real,
// unspecified cause and is never evidence of rejection or ringing.
type DialOutcome struct {
	DialStatus  string `json:"dial_status,omitempty"`
	HangupCause *uint8 `json:"hangup_cause,omitempty"`
}

func (s *Session) DialOutcome() DialOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.outcome
	if out.DialStatus == "" {
		out.DialStatus = "unknown"
	}
	if out.HangupCause != nil {
		v := *out.HangupCause
		out.HangupCause = &v
	}
	return out
}

// Allow the existing five-second AudioSocket setup margin after a late answer.
// Both deadlines are bounded by the call's remaining overall allowance.
func dialWindow(ctx context.Context, number string, seconds int, now time.Time) (int64, time.Time) {
	limit := now.Add(time.Duration(seconds) * time.Second)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(limit) {
		limit = deadline
	}
	wait := 45 * time.Second
	if budget.IsTestNumber(number) {
		wait = 25 * time.Second
	}
	ms := min(wait, limit.Sub(now)).Milliseconds()
	return ms, now.Add(min(wait+5*time.Second, limit.Sub(now)))
}

// AMI broadcasts every channel on each authenticated connection. DialState
// and DialEnd describe the destination leg, even when Uniqueid names a
// different, originating leg. Never borrow that leg's channel or status.
func (s *Session) observe(m map[string]string) bool {
	event, action, uid, dest := m["event"], m["actionid"], m["uniqueid"], m["destuniqueid"]
	if s.ID == "" || action != "" && action != s.ID {
		return false
	}
	if event == "OriginateResponse" || event == "" {
		if action != s.ID || uid != "" && uid != "<unknown>" && uid != s.ID {
			return false
		}
		return m["response"] == "Failure" || m["response"] == "Error"
	}
	channel := m["channel"]
	if (event == "DialState" || event == "DialEnd" || event == "DialBegin") && dest != "" {
		uid, channel = dest, m["destchannel"]
	}
	if uid != s.ID {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.HasPrefix(channel, "PJSIP/") && !strings.ContainsAny(channel, "\r\n") {
		s.channel = channel
	}
	switch event {
	case "DialState", "DialEnd":
		switch strings.ToUpper(m["dialstatus"]) {
		case "PROGRESS":
			if s.outcome.DialStatus == "" {
				s.outcome.DialStatus = "progress"
			}
		case "RINGING":
			s.ringing()
		case "BUSY":
			s.outcome.DialStatus = "busy"
		case "REJECTED":
			s.outcome.DialStatus = "rejected"
		case "CHANUNAVAIL", "CONGESTION", "UNAVAILABLE":
			s.outcome.DialStatus = "unavailable"
		}
	case "Newstate", "Newchannel":
		if strings.EqualFold(m["channelstatedesc"], "Ringing") || m["channelstate"] == "5" {
			s.ringing()
		}
	case "Hangup":
		if n, err := strconv.ParseUint(m["cause"], 10, 8); err == nil {
			cause := uint8(n)
			s.outcome.HangupCause = &cause
			switch cause {
			case 17:
				s.outcome.DialStatus = "busy"
			case 21:
				s.outcome.DialStatus = "rejected"
			case 1, 3, 20, 27, 34, 38, 41, 42, 44, 47:
				s.outcome.DialStatus = "unavailable"
			}
		}
		return true
	}
	return false
}

func (s *Session) ringing() {
	if s.outcome.DialStatus == "" || s.outcome.DialStatus == "progress" {
		s.outcome.DialStatus = "ringing"
	}
}

func (s *Session) readAMI(r *bufio.Reader) {
	defer s.stop()
	waitingCause := false
	for {
		m, e := message(r)
		if e != nil {
			return
		}
		if !s.observe(m) {
			continue
		}
		if m["event"] == "Hangup" {
			return
		}
		// OriginateResponse can arrive just before the correlated Hangup. Give
		// the reader a bounded chance to receive the actual cause before closing.
		if !waitingCause {
			waitingCause = true
			s.ami.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		}
	}
}
