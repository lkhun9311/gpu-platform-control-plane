package gateway

import (
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// The lost-records series is served under the exact name docs/05 tells an operator to query.
// The name is spelled in full here because the code assembles it from metricPrefix, so no other file states it.
// Mutation that turns this red: rename the series in usage.go, or stop reading the active ledger's Lost count.
func TestUsageRecordsLostSeriesName(t *testing.T) {
	const name = "gpuaas_gateway_usage_records_lost_total"
	store, err := usage.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	l := &UsageLedger{Store: store, Recorder: usage.NewRecorder(store, 4, nil, nil)}
	defer l.Recorder.Close()
	prev := activeUsage.Load()
	defer activeUsage.Store(prev)
	(&Server{}).RecordUsage(l)
	l.Recorder.AddLost(3)

	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		if got := f.GetMetric()[0].GetCounter().GetValue(); got != 3 {
			t.Fatalf("%s = %v, want 3", name, got)
		}
		return
	}
	t.Fatalf("%s is not served by the metrics registry", name)
}

// GatewayUsageNotCollected fires on a series that stays at zero, so a gateway that keeps no ledger must have no series.
func TestUsageExportReadsIsAbsentWithoutALedger(t *testing.T) {
	prev := activeUsage.Load()
	defer activeUsage.Store(prev)
	usageExportReads.Reset()
	if n := testutil.CollectAndCount(usageExportReads); n != 0 {
		t.Fatalf("%d series before the ledger is on, want none", n)
	}
	(&Server{}).RecordUsage(nil)
	if n := testutil.CollectAndCount(usageExportReads); n != 1 {
		t.Fatalf("%d series once the ledger is on, want 1 at zero so that a missing reader alerts", n)
	}
}
