/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	usageledger "github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

var usageT0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// usageLedger writes two priced records of tenant acme and returns the file's path.
func usageLedger(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := usageledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	c := 0.5
	var recs []usageledger.Record
	for _, id := range []string{"a", "b"} {
		recs = append(recs, usageledger.Record{EntryID: id, Tenant: "acme", Model: "m", Status: 200,
			Outcome: usageledger.OutcomeCompleted, Accuracy: usageledger.AccuracyEngineFinal, InputTokens: 1, OutputTokens: 2,
			CostUSD: &c, PriceSource: "s", StartedAt: usageT0, EndedAt: usageT0})
	}
	if _, err := s.Append(recs); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func gatewayScrape(completed int) string {
	return fmt.Sprintf(`# TYPE gpuaas_gateway_usage_requests_total counter
gpuaas_gateway_usage_requests_total{accuracy="engine_final",model="m",outcome="completed",tenant="acme"} %[1]d
# TYPE gpuaas_gateway_usage_tokens_total counter
gpuaas_gateway_usage_tokens_total{accuracy="engine_final",kind="input",model="m",tenant="acme"} %[1]d
gpuaas_gateway_usage_tokens_total{accuracy="engine_final",kind="output",model="m",tenant="acme"} %[2]d
# TYPE gpuaas_gateway_usage_cost_usd_total counter
gpuaas_gateway_usage_cost_usd_total{model="m",tenant="acme"} %[3]v
# TYPE gpuaas_gateway_usage_records_lost_total counter
gpuaas_gateway_usage_records_lost_total 0
`, completed, 2*completed, 0.5*float64(completed))
}

func TestUsageInvoiceCommand(t *testing.T) {
	ledger := usageLedger(t)
	var out bytes.Buffer
	err := invoice(&out, []string{"-ledger", ledger, "-tenant", "acme", "-from", "2026-12-01T00:00:00Z",
		"-to", "2026-12-02T00:00:00Z", "-format", "json"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"pricedCostUSD": "1.000000000"`) {
		t.Fatalf("want a priced cost of 1.000000000:\n%s", out.String())
	}
}

// Mutation that turns this red: remove the os.Stat check, so usageledger.Open creates the missing file.
func TestUsageInvoiceRefusesALedgerThatDoesNotExist(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.db")
	err := invoice(&bytes.Buffer{}, []string{"-ledger", missing, "-tenant", "acme",
		"-from", "2026-12-01T00:00:00Z", "-to", "2026-12-02T00:00:00Z"})
	if err == nil {
		t.Fatal("a missing ledger was read")
	}
	if _, statErr := os.Stat(missing); statErr == nil {
		t.Fatal("the refusal created the ledger it refused")
	}
}

func TestUsageInvoiceRefusesAMissingPeriod(t *testing.T) {
	if err := invoice(&bytes.Buffer{}, []string{"-ledger", usageLedger(t), "-tenant", "acme"}); err == nil {
		t.Fatal("an invoice without a period was built")
	}
}

// The same ledger given twice holds every entry twice, which the invoice must refuse rather than bill double.
func TestUsageInvoiceRefusesTheSameLedgerTwice(t *testing.T) {
	ledger := usageLedger(t)
	err := invoice(&bytes.Buffer{}, []string{"-ledger", ledger, "-ledger", ledger, "-tenant", "acme",
		"-from", "2026-12-01T00:00:00Z", "-to", "2026-12-02T00:00:00Z"})
	if !errors.Is(err, usageledger.ErrDuplicateEntries) {
		t.Fatalf("want a duplicate refusal, got %v", err)
	}
}

// Mutation that turns this red: return nil from reconcile whatever the verdict.
func TestUsageReconcileCommandExitsNonZeroOnFail(t *testing.T) {
	ledger := usageLedger(t)
	var out bytes.Buffer
	if err := reconcile(&out, []string{"-ledger", ledger, "-metrics", writeFile(t, gatewayScrape(2))}); err != nil {
		t.Fatalf("an agreeing scrape failed: %v\n%s", err, out.String())
	}
	if !strings.HasPrefix(out.String(), "PASS") {
		t.Fatalf("want PASS:\n%s", out.String())
	}
	out.Reset()
	err := reconcile(&out, []string{"-ledger", ledger, "-metrics", writeFile(t, gatewayScrape(3))})
	if !errors.Is(err, errReconcileFailed) || !strings.HasPrefix(out.String(), "FAIL") {
		t.Fatalf("want FAIL and a non-zero exit, got %v:\n%s", err, out.String())
	}
}

func TestUsageReconcileRefusesTwoInputs(t *testing.T) {
	ledger := usageLedger(t)
	err := reconcile(&bytes.Buffer{}, []string{"-ledger", ledger, "-ledger", ledger,
		"-metrics", writeFile(t, gatewayScrape(2))})
	if err == nil {
		t.Fatal("two inputs were compared against one process's counters")
	}
}

// Mutation that turns this red: read -ledger with usageledger.Open, which initialises what it opens.
func TestUsageCommandsRefuseAFileThatIsNotALedgerAndLeaveItAlone(t *testing.T) {
	empty := writeFile(t, "")
	before, err := os.ReadFile(empty)
	if err != nil {
		t.Fatal(err)
	}
	err = invoice(&bytes.Buffer{}, []string{"-ledger", empty, "-tenant", "acme",
		"-from", "2026-12-01T00:00:00Z", "-to", "2026-12-02T00:00:00Z"})
	if err == nil {
		t.Fatal("a zero-byte file was invoiced")
	}
	if err := reconcile(&bytes.Buffer{}, []string{"-ledger", empty, "-metrics", writeFile(t, gatewayScrape(0))}); err == nil {
		t.Fatal("a zero-byte file was reconciled")
	}
	after, err := os.ReadFile(empty)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("the refused file now holds %d bytes", len(after))
	}
}

// Mutation that turns this red: parse with fs.Parse alone, which stops at the first positional argument.
func TestUsageCommandsRefuseLeftoverArguments(t *testing.T) {
	ledger := usageLedger(t)
	err := invoice(&bytes.Buffer{}, []string{"-ledger", ledger, "-tenant", "acme", "stray",
		"-from", "2026-12-01T00:00:00Z", "-to", "2026-12-02T00:00:00Z"})
	if err == nil {
		t.Fatal("invoice accepted a stray argument")
	}
	err = reconcile(&bytes.Buffer{}, []string{"-ledger", ledger, "-metrics", writeFile(t, gatewayScrape(2)), "stray"})
	if err == nil {
		t.Fatal("reconcile accepted a stray argument")
	}
}

// An explicit -through-seq 0 selects no row, unlike an absent one, and an equal pair is an idle interval.
// Mutation that turns this red: read -through-seq 0 as no bound.
func TestUsageReconcileReadsAnExplicitZeroBound(t *testing.T) {
	ledger := usageLedger(t)
	var out bytes.Buffer
	err := reconcile(&out, []string{"-ledger", ledger, "-metrics", writeFile(t, gatewayScrape(0)), "-through-seq", "0"})
	if err != nil || !strings.Contains(out.String(), "0 rows compared") {
		t.Fatalf("-through-seq 0 did not select an empty interval: %v\n%s", err, out.String())
	}
	out.Reset()
	err = reconcile(&out, []string{"-ledger", ledger, "-metrics", writeFile(t, gatewayScrape(0)),
		"-after-seq", "2", "-through-seq", "2"})
	if err != nil || !strings.Contains(out.String(), "0 rows compared") {
		t.Fatalf("an idle interval was refused: %v\n%s", err, out.String())
	}
	err = reconcile(&bytes.Buffer{}, []string{"-ledger", ledger, "-metrics", writeFile(t, gatewayScrape(0)),
		"-after-seq", "2", "-through-seq", "1"})
	if err == nil {
		t.Fatal("-through-seq below -after-seq was accepted")
	}
}

// The gateway's retention has deleted records of the period from the file the command reads.
// The command summed what was left and printed it as the period's invoice.
// Mutation that turns this red: build the invoice with BuildPartialInvoice whether or not -allow-partial is given.
func TestUsageInvoiceRefusesAPrunedPeriodUnlessPartialIsAccepted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := usageledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	c := 0.5
	var recs []usageledger.Record
	for i, at := range []time.Time{usageT0, usageT0.Add(24 * time.Hour), usageT0.Add(48 * time.Hour)} {
		recs = append(recs, usageledger.Record{EntryID: fmt.Sprintf("e%d", i), Tenant: "acme", Model: "m", Status: 200,
			Outcome: usageledger.OutcomeCompleted, Accuracy: usageledger.AccuracyEngineFinal, InputTokens: 1, OutputTokens: 2,
			CostUSD: &c, PriceSource: "s", StartedAt: at, EndedAt: at})
	}
	if _, err := s.Append(recs); err != nil {
		t.Fatal(err)
	}
	cutoff := usageT0.Add(time.Hour)
	if n, err := s.Prune(t.Context(), cutoff); err != nil || n != 1 {
		t.Fatalf("pruned %d, err %v", n, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	args := []string{"-ledger", path, "-tenant", "acme", "-from", "2026-12-01T00:00:00Z", "-to", "2026-12-04T00:00:00Z"}

	var out bytes.Buffer
	err = invoice(&out, args)
	if !errors.Is(err, usageledger.ErrPeriodPruned) || out.Len() != 0 {
		t.Fatalf("err %v with output %q, want ErrPeriodPruned and nothing printed", err, out.String())
	}
	// The mark is one nanosecond past the end of the record that was deleted.
	if !strings.Contains(err.Error(), usageT0.Add(time.Nanosecond).Format(time.RFC3339Nano)) {
		t.Fatalf("the refusal does not name the time records may be missing before: %v", err)
	}

	out.Reset()
	if err := invoice(&out, append(args, "-allow-partial", "-format", "json")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"partial": true`) || !strings.Contains(out.String(), `"pricedCostUSD": "1.000000000"`) {
		t.Fatalf("want a partial invoice of the two records left:\n%s", out.String())
	}

	// A period that starts at the cutoff needs no flag and is not marked.
	out.Reset()
	if err := invoice(&out, []string{"-ledger", path, "-tenant", "acme", "-from", cutoff.Format(time.RFC3339Nano),
		"-to", "2026-12-04T00:00:00Z", "-format", "json"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), `"partial":`) {
		t.Fatalf("an invoice after the cutoff is marked partial:\n%s", out.String())
	}
}
