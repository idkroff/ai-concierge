package asterisk

import (
	"concierge/internal/budget"
	"testing"
)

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
