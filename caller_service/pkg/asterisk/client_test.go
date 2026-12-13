package asterisk

import (
	"bytes"
	"concierge/internal/budget"
	"net"
	"testing"
	"time"
)

func TestRTPPrerollPreservesFirstFrame(t *testing.T) {
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	s := &Session{audio: make(chan []byte, 2), Done: make(chan struct{}), Drained: make(chan struct{})}
	defer close(s.Done)
	frame := bytes.Repeat([]byte{0x15, 0x21}, 160)
	s.audio <- frame
	s.audio <- nil
	start := time.Now()
	go s.play(left)
	right.SetReadDeadline(start.Add(5 * time.Second))
	silent := 0
	for {
		typ, pcm, err := packet(right)
		if err != nil || typ != 0x10 || len(pcm) != 320 {
			t.Fatal("invalid playout", err)
		}
		if bytes.Equal(pcm, make([]byte, 320)) {
			silent++
			continue
		}
		if silent == 0 || time.Since(start) < 1200*time.Millisecond || !bytes.Equal(pcm, frame) {
			t.Fatal("first voiced frame clipped or delivered too early")
		}
		return
	}
}

func TestProbeRouting(t *testing.T) {
	for _, sip := range []string{"false", "true"} {
		for _, probe := range []string{"false", "true"} {
			t.Setenv("SIP_ENABLED", sip)
			t.Setenv("SIP_PROBE_ENABLED", probe)
			want := ""
			if sip == "true" && probe == "true" {
				want = "PJSIP/202@probe-out"
			}
			if got := destination(budget.ProbeNumber); got != want {
				t.Fatal(got)
			}
			if destination("202") != "" || destination("70000000002") != "" || destination("70000000001@zvonok") != "" {
				t.Fatal("invalid destination permitted")
			}
		}
	}
}

func TestOnlyBotTemplatesSelectFixture(t *testing.T) {
	const prior = "У клиента есть бронь в Сосны на 14.12.2026 19:00 по Москве, 2 гостя на имя Анна. "
	const after = " Получи явное подтверждение от ресторана. При отказе узнай причину. Не меняй параметры без согласования."
	const cancel = prior + "Отмени эту бронь." + after
	const change = prior + "Перенеси именно эту бронь на 15.12.2026 20:30 по Москве." + after
	for _, c := range []struct{ task, kind string }{
		{cancel, "cancel"}, {change, "reschedule"}, {change + " Пожелания клиента: у окна", "reschedule"},
		{"Забронируй столик в Сосны на 15.12.2026 20:30 по Москве, 2 гостя." + after, "root"},
		{"Позвони. " + cancel, "root"}, {prior + "Отмени эту бронь.", "root"},
		{prior + "Перенеси именно эту бронь на 31.02.2026 20:30 по Москве." + after, "root"},
		{"\r\nVariable: TEST_PROMPT=../../secret", "root"},
	} {
		for _, n := range []string{budget.TestNumber, budget.ProbeNumber} {
			if got := scenarioHeader(n, c.task); got != "Variable: TEST_PROMPT="+c.kind+"\r\n" {
				t.Errorf("want %s got %q", c.kind, got)
			}
		}
		if scenarioHeader("74950000000", c.task) != "" {
			t.Fatal("scenario leaked to normal call")
		}
	}
}
