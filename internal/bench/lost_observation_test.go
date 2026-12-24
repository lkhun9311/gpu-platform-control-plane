package bench

import (
	"strings"
	"testing"
)

// premiumRows is n premium requests that completed with the given TTFT, and empties that answered 200 and [DONE] with no content frame.
func premiumRows(arm string, n int, ttftMs int64, empties int) []RawRow {
	var rows []RawRow
	for i := range n {
		rows = append(rows, RawRow{Index: i, Arm: arm, Tenant: PremiumTenant, SendUnixNanos: 1e9, FirstTokenUnixNanos: 1e9 + ttftMs*1e6,
			EndUnixNanos: 1e9 + ttftMs*1e6 + 4e7, HTTPStatus: 200, OutputTokens: 4, StreamTerminated: true, TerminationRecorded: true})
	}
	for i := range empties {
		rows = append(rows, RawRow{Index: n + i, Arm: arm, Tenant: PremiumTenant, SendUnixNanos: 1e9, EndUnixNanos: 1e9 + 30e9,
			HTTPStatus: 200, StreamTerminated: true, TerminationRecorded: true})
	}
	return rows
}

// A premium request that ended with no content frame has no latency, and the sender names no error for it.
// It is a lost observation like a transport failure, so one percent of them censors the tail and fewer does not.
// Mutation that turns it red: skip the row in Summarize instead of counting it lost.
func TestAPremiumStreamWithNoContentCensorsTheTail(t *testing.T) {
	for _, c := range []struct {
		empties int
		want    bool
	}{{0, false}, {1, false}, {2, true}, {200, true}} {
		s := Summarize(ArmR1, premiumRows(ArmR1, 200-min(c.empties, 199), 50, c.empties))
		if s.Censored != c.want {
			t.Fatalf("%d of %d premium requests carried no content: censored=%t, want %t", c.empties, s.Total, s.Censored, c.want)
		}
	}
	// The transport failure is counted by its own branch, and stays counted.
	rows := premiumRows(ArmR1, 198, 50, 0)
	rows = append(rows, RawRow{Index: 198, Tenant: PremiumTenant, SendUnixNanos: 1e9, EndUnixNanos: 2e9, ErrorKind: "transport"},
		RawRow{Index: 199, Tenant: PremiumTenant, SendUnixNanos: 1e9, EndUnixNanos: 2e9, ErrorKind: "transport"})
	if s := Summarize(ArmR1, rows); !s.Censored {
		t.Fatal("two transport failures in 200 premium requests left the tail uncensored")
	}
}

// The M5-b verdict cannot pass over an arm that answered half its premium requests with an empty stream.
func TestTheVerdictIsInvalidOverEmptyPremiumStreams(t *testing.T) {
	arm := func(name string, ttftMs int64, empties int) ArmSummary {
		rows := premiumRows(name, 300, ttftMs, empties)
		for i := range 10 {
			rows = append(rows, RawRow{Index: 1000 + i, Arm: name, Tenant: NoisyTenant, IsNoisy: true, SendUnixNanos: 1e9, FirstTokenUnixNanos: 2e9,
				EndUnixNanos: 3e9, HTTPStatus: 200, OutputTokens: 4, StreamTerminated: true, TerminationRecorded: true,
				EstInputTokens: 8000, ExactInputTokens: 7000, Tier: "standard"})
		}
		return Summarize(name, rows)
	}
	r1, b, c := arm(ArmR1, 100, 0), arm("static-cap", 200, 0), arm("kv-aware", 110, 300)
	checks := EvaluateChecks(r1, b, c, CI{Lo: 0.5, Hi: 0.6, Valid: true}, 0.05)
	if checks.OverallPass {
		t.Fatal("the verdict passed with 300 of 600 premium requests carrying no first token")
	}
	if out := FormatReport([]ArmSummary{r1, b, c}, &checks, 0.05); !strings.Contains(out, "RUN INVALID") {
		t.Fatalf("the report does not say the run is invalid:\n%s", out)
	}
}
