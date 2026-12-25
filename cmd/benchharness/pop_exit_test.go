package main

import (
	"strings"
	"testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/bench"
)

// The paid runner calls `benchharness report ... || fail`, so a load gate that fired or could not be read has to exit non-zero.
// Mutation that turns it red: return nil for a NotEvaluable gate in popRunInvalid.
func TestAPoPGateThatFiredOrCouldNotBeReadIsAnError(t *testing.T) {
	for _, c := range []struct {
		r    bench.PoPReading
		want string
	}{
		{bench.PoPReading{ID: "4", Fired: true, Detail: "d"}, "run invalid: reading 4 fired"},
		{bench.PoPReading{ID: "4b", Fired: true, Detail: "d"}, "run invalid: reading 4b fired"},
		{bench.PoPReading{ID: "4", NotEvaluable: true, Detail: "censored"}, "run not scorable: reading 4 could not be evaluated"},
		{bench.PoPReading{ID: "4b", NotEvaluable: true, Detail: "d"}, "run not scorable: reading 4b"},
		{bench.PoPReading{ID: "4"}, ""},
		{bench.PoPReading{ID: "2", NotEvaluable: true}, ""},
		{bench.PoPReading{ID: "3", Fired: true}, ""},
	} {
		err := popRunInvalid(bench.PoPResult{Readings: []bench.PoPReading{c.r}})
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%+v: unexpected error %v", c.r, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%+v: error %v, want %q", c.r, err, c.want)
		}
	}
}
