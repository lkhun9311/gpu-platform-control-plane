package main

import (
	"strings"
	"testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/bench"
)

// Every price-of-protection reading is a ratio against R1 or the control, so evidence without one has no reading.
// A wrapper gates on the exit status, so that state must not exit zero.
// Mutation that turns it red: return nil from evaluatePoP when an arm is missing.
func TestPriceOfProtectionReportNeedsItsBaselineAndControl(t *testing.T) {
	cell := bench.PriceOfProtectionArm(256, "fcfs")
	for _, c := range []struct {
		arms    []string
		missing []string
	}{
		{[]string{bench.ArmR1, cell}, []string{bench.ArmDefaultFCFS}},
		{[]string{bench.ArmDefaultFCFS, cell}, []string{bench.ArmR1}},
		{[]string{cell}, []string{bench.ArmR1, bench.ArmDefaultFCFS}},
	} {
		arms := c.arms
		dir := t.TempDir()
		var args []string
		for _, arm := range arms {
			args = append(args, "--raw", writeRaw(t, dir, "raw-"+arm+"-1.jsonl", rowsFor(bench.StudyPriceOfProtection, arm, "T")))
		}
		_, err := captureBoth(t, func() error { return report(args) })
		for _, missing := range c.missing {
			if err == nil || !strings.Contains(err.Error(), "no "+missing+" arm") {
				t.Errorf("without %v: report returned %v, want an error naming %s", c.missing, err, missing)
			}
		}
	}
}
