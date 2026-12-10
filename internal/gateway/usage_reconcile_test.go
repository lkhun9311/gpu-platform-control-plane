package gateway

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// scrapeRegistry renders the process registry as the metrics port serves it.
// The process start time the baseline needs is on it because this test binary, like the gateway's, imports
// controller-runtime's controller packages, which register the process collector.
func scrapeRegistry(t *testing.T) usage.CounterSnapshot {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for _, f := range families {
		if _, err := expfmt.MetricFamilyToText(&buf, f); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := usage.ParseCounters(&buf)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// Rows written through the recorder with the gateway's own hook reconcile against the gateway's own registry.
// The usage package spells the series names and labels out on its own, so this is the test that fails when either
// side renames one, or when the hook and the reconciliation project a record onto the labels differently.
// Mutations that turn this red: rename a usage series or label in usage.go, or label a refused record by its model.
func TestUsageLedgerReconcilesAgainstTheGatewayCounters(t *testing.T) {
	store, err := usage.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	const tenant = "reconcile-contract"
	before := scrapeRegistry(t)

	rec := usage.NewRecorder(store, 16, ObserveUsageWritten(nil), nil)
	now := time.Now()
	priced := 0.25
	for _, r := range []usage.Record{
		{EntryID: "e1", Tenant: tenant, Model: "m", Status: 200, Outcome: usage.OutcomeCompleted,
			Accuracy: usage.AccuracyEngineFinal, InputTokens: 11, OutputTokens: 7, CostUSD: &priced, PriceSource: "s"},
		{EntryID: "e2", Tenant: tenant, Model: "m", Status: 200, Outcome: usage.OutcomeCutShort, CutShort: "client_gone",
			Accuracy: usage.AccuracyEnginePartial, InputTokens: 5, OutputTokens: 3},
		{EntryID: "e3", Tenant: tenant, Model: "m", Status: 200, Outcome: usage.OutcomeIncomplete,
			Accuracy: usage.AccuracyEstimated, ContentEvents: 4},
		{EntryID: "e4", Tenant: tenant, Model: "whatever-the-body-said", Status: 429, Outcome: usage.OutcomeRefused,
			Accuracy: usage.AccuracyUnknown},
	} {
		r.StartedAt, r.EndedAt = now, now
		if !rec.Submit(r) {
			t.Fatalf("record %s was not accepted", r.EntryID)
		}
	}
	rec.Close()

	diff, err := scrapeRegistry(t).Since(before)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := usage.ReadStore(context.Background(), store, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := usage.Reconcile(rows, diff, usage.ReconcileOptions{Tenant: tenant, BaselineCost: before.Cost})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Pass || got.Rows != 4 {
		t.Fatalf("want a pass over 4 rows:\n%s", got.Text())
	}

	// The same comparison with one row taken out of the ledger's side must fail, or the pass above proves nothing.
	short, err := usage.Reconcile(usage.Ledgers{IDs: rows.IDs, Rows: rows.Rows[1:]}, diff, usage.ReconcileOptions{Tenant: tenant, BaselineCost: before.Cost})
	if err != nil {
		t.Fatal(err)
	}
	if short.Pass {
		t.Fatalf("a ledger short by one row passed:\n%s", short.Text())
	}
}
