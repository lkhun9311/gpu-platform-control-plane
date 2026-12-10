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

// The import is named usageledger because main.go already has a func usage.
// The usage commands read the gateway's usage ledger, which is a second durable record beside the operations ledger.
// Design of record: docs/superpowers/specs/2026-12-10-usage-invoice-reconciliation.md.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	usageledger "github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

const usageCommandsHelp = `platformctl reads the gateway's usage ledger.

  platformctl usage invoice -tenant T -from RFC3339 -to RFC3339 (-ledger PATH | -export PATH)... [-format text|json]
        one tenant's records that ended in [from, to), by model, accuracy and price source.
        -ledger and -export may each be given more than once, one per gateway replica.

  platformctl usage reconcile (-ledger PATH | -export PATH) -metrics SCRAPE [-metrics-baseline SCRAPE]
        [-after-seq N] [-through-seq N] [-tenant T] [-format text|json]
        compare one ledger with the gateway process's own usage counters, scraped from its metrics port.
        Exits 1 on FAIL.
`

// paths is a flag that may be given more than once.
type paths []string

func (p *paths) String() string { return strings.Join(*p, ",") }
func (p *paths) Set(v string) error {
	if v == "" {
		return errors.New("an empty path")
	}
	*p = append(*p, v)
	return nil
}

// Output formats.
const (
	formatText = "text"
	formatJSON = "json"
)

// errReconcileFailed makes a FAIL exit non-zero after the report is printed, so a script can gate on it.
var errReconcileFailed = errors.New("the ledger and the counters disagree")

func invoice(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("invoice", flag.ContinueOnError)
	var ledgers, exports paths
	fs.Var(&ledgers, "ledger", "an existing usage ledger SQLite file; repeatable")
	fs.Var(&exports, "export", "a file of export pages as GET /usage/records answers them; repeatable")
	tenant := fs.String("tenant", "", "the tenant to invoice (required)")
	fromS := fs.String("from", "", "start of the period, inclusive, RFC 3339 (required)")
	toS := fs.String("to", "", "end of the period, exclusive, RFC 3339 (required)")
	format := fs.String("format", formatText, "text or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tenant == "" {
		return errors.New("-tenant is required")
	}
	// The period has no default: an invoice for a period nobody named is not one anyone asked for.
	from, err := parseBound("from", *fromS)
	if err != nil {
		return err
	}
	to, err := parseBound("to", *toS)
	if err != nil {
		return err
	}
	if err := checkFormat(*format); err != nil {
		return err
	}
	rows, err := readInputs(ledgers, exports)
	if err != nil {
		return err
	}
	inv, err := usageledger.BuildInvoice(rows, *tenant, from, to)
	if err != nil {
		return err
	}
	var b []byte
	if *format == formatJSON {
		b, err = inv.JSON()
	} else {
		b, err = inv.Text()
	}
	if err != nil {
		return err
	}
	_, err = out.Write(b)
	return err
}

func reconcile(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("reconcile", flag.ContinueOnError)
	var ledgers, exports paths
	fs.Var(&ledgers, "ledger", "an existing usage ledger SQLite file")
	fs.Var(&exports, "export", "a file of export pages as GET /usage/records answers them")
	metricsPath := fs.String("metrics", "", "a scrape of the gateway's metrics port, Prometheus text format (required)")
	baselinePath := fs.String("metrics-baseline", "",
		"an earlier scrape of the same process; the rows are compared with the increase since it")
	afterSeq := fs.Int64("after-seq", 0, "compare only rows with a seq above this")
	throughSeq := fs.Int64("through-seq", 0, "compare only rows with a seq up to this; 0 means no bound")
	tenant := fs.String("tenant", "", "compare only this tenant's rows and series")
	format := fs.String("format", formatText, "text or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// One process's counters describe one file, so a second input could only be compared against the wrong counters.
	if len(ledgers)+len(exports) != 1 {
		return errors.New("give exactly one -ledger or -export")
	}
	if *metricsPath == "" {
		return errors.New("-metrics is required")
	}
	if *afterSeq < 0 || *throughSeq < 0 || (*throughSeq > 0 && *throughSeq <= *afterSeq) {
		return errors.New("-after-seq and -through-seq must be non-negative, and -through-seq above -after-seq")
	}
	if err := checkFormat(*format); err != nil {
		return err
	}
	counters, err := readScrape(*metricsPath)
	if err != nil {
		return err
	}
	opt := usageledger.ReconcileOptions{AfterSeq: *afterSeq, ThroughSeq: *throughSeq, Tenant: *tenant}
	if *baselinePath != "" {
		base, err := readScrape(*baselinePath)
		if err != nil {
			return err
		}
		if counters, err = counters.Since(base); err != nil {
			return err
		}
		opt.BaselineCost = base.Cost
	}
	rows, err := readInputs(ledgers, exports)
	if err != nil {
		return err
	}
	rec, err := usageledger.Reconcile(rows, counters, opt)
	if err != nil {
		return err
	}
	b := rec.Text()
	if *format == formatJSON {
		if b, err = rec.JSON(); err != nil {
			return err
		}
	}
	if _, err := out.Write(b); err != nil {
		return err
	}
	if !rec.Pass {
		return errReconcileFailed
	}
	return nil
}

func parseBound(name, v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, fmt.Errorf("-%s is required", name)
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("-%s is not an RFC 3339 time: %w", name, err)
	}
	return t, nil
}

func checkFormat(f string) error {
	if f != formatText && f != formatJSON {
		return fmt.Errorf("-format %q is neither text nor json", f)
	}
	return nil
}

func readScrape(path string) (usageledger.CounterSnapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return usageledger.CounterSnapshot{}, err
	}
	defer func() { _ = f.Close() }()
	snap, err := usageledger.ParseCounters(f)
	if err != nil {
		return snap, fmt.Errorf("%s: %w", path, err)
	}
	return snap, nil
}

// readInputs reads every ledger and export into one row set.
func readInputs(ledgers, exports paths) ([]usageledger.LedgerRow, error) {
	if len(ledgers)+len(exports) == 0 {
		return nil, errors.New("give at least one -ledger or -export")
	}
	var rows []usageledger.LedgerRow
	for _, p := range ledgers {
		// usageledger.Open creates a missing file, which would then answer every question with "nothing".
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("usage ledger %s: %w", p, err)
		}
		s, err := usageledger.Open(p)
		if err != nil {
			return nil, err
		}
		r, err := usageledger.ReadStore(context.Background(), s, nil)
		_ = s.Close()
		if err != nil {
			return nil, fmt.Errorf("read usage ledger %s: %w", p, err)
		}
		rows = append(rows, r...)
	}
	for _, p := range exports {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		r, err := usageledger.ReadExport(f)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		rows = append(rows, r...)
	}
	return rows, nil
}
