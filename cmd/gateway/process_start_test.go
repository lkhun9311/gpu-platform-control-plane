package main

import (
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// The reconciliation's baseline mode refuses two scrapes unless both carry the process start time, so the binary must
// serve it.
// It comes from controller-runtime's process collector, which reaches this binary only through an import of the
// controller packages, so dropping that import would quietly make every baseline reconciliation a refusal.
// Mutation that turns this red: stop registering the process collector on the registry the metrics port serves.
func TestTheGatewayServesItsProcessStartTime(t *testing.T) {
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == usage.SeriesProcessStart {
			if v := f.GetMetric()[0].GetGauge().GetValue(); v <= 0 {
				t.Fatalf("%s = %v", usage.SeriesProcessStart, v)
			}
			return
		}
	}
	t.Fatalf("%s is not on the registry the metrics port serves", usage.SeriesProcessStart)
}
