package gateway

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// usageKey is one usage series: the documented attribute values.
type usageKey struct{ tenant, model, outcome, accuracy string }

// usageSums is what one series has counted.
type usageSums struct{ requests, input, output int64 }

// collectUsage reads every usage data point from reader, failing on any data point whose attributes are not exactly
// the documented keys, or that is not a cumulative monotonic integer sum.
func collectUsage(t *testing.T, reader sdkmetric.Reader) map[usageKey]usageSums {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	want := make([]string, 0, len(UsageAttributeKeys))
	for _, k := range UsageAttributeKeys {
		want = append(want, string(k))
	}
	slices.Sort(want)
	got := map[usageKey]usageSums{}
	for _, sm := range rm.ScopeMetrics {
		if sm.Scope.Name != UsageMeterScope {
			t.Fatalf("instrument scope %q, want %q", sm.Scope.Name, UsageMeterScope)
		}
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok || !sum.IsMonotonic || sum.Temporality != metricdata.CumulativeTemporality {
				t.Fatalf("%s is %T (monotonic and cumulative wanted)", m.Name, m.Data)
			}
			for _, dp := range sum.DataPoints {
				var keys []string
				for _, kv := range dp.Attributes.ToSlice() {
					keys = append(keys, string(kv.Key))
				}
				slices.Sort(keys)
				if !slices.Equal(keys, want) {
					t.Fatalf("%s data point carries attributes %v, want exactly %v", m.Name, keys, want)
				}
				v := func(k string) string { s, _ := dp.Attributes.Value(attribute.Key(k)); return s.AsString() }
				k := usageKey{v("tenant"), v("model"), v("outcome"), v("accuracy")}
				s := got[k]
				switch m.Name {
				case UsageRequestsMetric:
					s.requests += dp.Value
				case UsageInputTokensMetric:
					s.input += dp.Value
				case UsageOutputTokensMetric:
					s.output += dp.Value
				default:
					t.Fatalf("undocumented usage instrument %q", m.Name)
				}
				got[k] = s
			}
		}
	}
	return got
}

// The OTLP counters count exactly the rows the ledger holds, per series, for a mix of outcomes and accuracies.
// A record the store refuses and a resubmitted entry the ledger already holds are counted by neither.
// Mutations that turn this red: drop the hook's OTLP call, label a refused record by its model, add an attribute, or
// have the recorder report a skipped duplicate or a store-refused record as written.
func TestUsageOTLPCountersReconcileWithTheLedger(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	// The limit is far above the series this test makes, and stated so the SDK's default cannot fold any of them.
	meter, err := NewUsageMeter(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader),
		sdkmetric.WithCardinalityLimit(1000)))
	if err != nil {
		t.Fatal(err)
	}
	store, err := usage.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	rec := usage.NewRecorder(store, 64, ObserveUsageWritten(meter), nil)

	now := time.Now()
	r := func(id, tenant, model, outcome, cut, accuracy string, status int, in, out, events int64) usage.Record {
		return usage.Record{EntryID: id, Tenant: tenant, Model: model, Status: status, Outcome: outcome,
			CutShort: cut, Accuracy: accuracy, InputTokens: in, OutputTokens: out, ContentEvents: events,
			StartedAt: now, EndedAt: now}
	}
	records := []usage.Record{
		r("c1", "acme", "llama", usage.OutcomeCompleted, "", usage.AccuracyEngineFinal, 200, 100, 20, 0),
		r("c2", "acme", "llama", usage.OutcomeCompleted, "", usage.AccuracyEngineFinal, 200, 7, 3, 0),
		r("c3", "beta", "qwen", usage.OutcomeCompleted, "", usage.AccuracyEngineFinal, 200, 40, 9, 0),
		r("s1", "acme", "llama", usage.OutcomeCutShort, "client_gone", usage.AccuracyEnginePartial, 200, 55, 11, 0),
		r("e1", "beta", "qwen", usage.OutcomeCompleted, "", usage.AccuracyEstimated, 200, 0, 0, 17),
		r("x1", "acme", "llama", usage.OutcomeFailed, "", usage.AccuracyUnknown, 502, 0, 0, 0),
		// A refused request's model is whatever its body said, so its series has an empty model.
		r("r1", "acme", "made-up-by-caller", usage.OutcomeRefused, "", usage.AccuracyUnknown, 429, 0, 0, 0),
		r("r2", "beta", "another-made-up", usage.OutcomeRefused, "", usage.AccuracyUnknown, 401, 0, 0, 0),
		// The store refuses an estimated record with tokens, so it is lost and must not be counted as usage.
		r("bad", "acme", "llama", usage.OutcomeCompleted, "", usage.AccuracyEstimated, 200, 999, 999, 3),
		// The same entry again is skipped by the ledger, so it is counted once.
		r("c1", "acme", "llama", usage.OutcomeCompleted, "", usage.AccuracyEngineFinal, 200, 100, 20, 0),
	}
	for _, x := range records {
		if !rec.Submit(x) {
			t.Fatalf("the recorder did not take %s", x.EntryID)
		}
	}
	rec.Close()
	if rec.Lost() != 1 {
		t.Fatalf("lost %d records, want the 1 the store refused", rec.Lost())
	}

	page, err := store.After(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 8 {
		t.Fatalf("the ledger holds %d rows, want 8", len(page.Records))
	}
	ledger := map[usageKey]usageSums{}
	for _, row := range page.Records {
		model := row.Model
		if row.Outcome == usage.OutcomeRefused {
			model = ""
		}
		k := usageKey{row.Tenant, model, row.Outcome, row.Accuracy}
		s := ledger[k]
		s.requests++
		s.input += row.InputTokens
		s.output += row.OutputTokens
		ledger[k] = s
	}
	got := collectUsage(t, reader)
	if len(got) != len(ledger) {
		t.Fatalf("OTLP series %v, ledger series %v", got, ledger)
	}
	for k, want := range ledger {
		if got[k] != want {
			t.Errorf("series %+v: OTLP %+v, ledger %+v", k, got[k], want)
		}
	}
	// The ledger's own totals, spelled out, so the comparison above cannot pass by both sides being empty or wrong alike.
	var total usageSums
	for _, s := range got {
		total.requests += s.requests
		total.input += s.input
		total.output += s.output
	}
	if total != (usageSums{requests: 8, input: 202, output: 43}) {
		t.Fatalf("OTLP totals %+v, want 8 requests, 202 input and 43 output tokens", total)
	}
}

// A nil meter is the hook of a gateway that does not export usage over OTLP, and it must still move the Prometheus
// series without panicking.
func TestUsageHookWithoutOTLPMeter(t *testing.T) {
	ObserveUsageWritten(nil)(usage.Record{Tenant: "acme", Model: "llama", Outcome: usage.OutcomeCompleted,
		Accuracy: usage.AccuracyEngineFinal, InputTokens: 1, OutputTokens: 1})
}
