package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

// The table simulates a mean of per-repetition ratios, and the report judges a run by another statistic.
// A reader sizing a run from the table must be told which gate it describes.
// Mutation that turns it red: drop the notice from power's output.
func TestPowerSaysWhichGateItSimulates(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	runErr := power([]string{"-reps", "4", "-trials", "20"})
	os.Stdout = stdout
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil || runErr != nil {
		t.Fatalf("power: %v; read: %v", runErr, err)
	}
	for _, want := range []string{
		"This approximates the gate",
		"ratio of pooled p99s with a paired block interval, which this table does not simulate",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the output does not say %q:\n%s", want, out)
		}
	}
}
