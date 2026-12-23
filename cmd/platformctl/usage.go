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
        [-allow-partial]
        one tenant's records that ended in [from, to), by model, accuracy and price source.
        -ledger and -export may each be given more than once, one per gateway replica.
        A period that starts before the time a -ledger file was pruned to is refused, because its early records may
        be deleted, and so is any period of a file that does not record pruning; -allow-partial prints it anyway,
        marked partial.
        An -export carries no such mark, so export it before the gateway's --usage-retention reaches the period.

  platformctl usage reconcile (-ledger PATH | -export PATH) -metrics SCRAPE [-metrics-baseline SCRAPE]
        [-after-seq N] [-through-seq N] [-tenant T] [-format text|json]
        compare one ledger with the gateway process's own usage counters, scraped from its metrics port.
        Exits 1 on FAIL.

Both read every row of every input into memory, about 0.5 KB a row, so ten million rows need several GB.
-ledger opens the file read-only, but SQLite may leave an empty -wal and a -shm beside a WAL-mode ledger and needs a
writable directory for them; point -ledger at a copy when the directory must not change or is read-only.
Make that copy with SQLite's backup (sqlite3 usage.db ".backup copy.db"), or read the gateway's /usage/records export
instead: a plain copy of the .db file alone omits committed rows still in its -wal, which a gateway that crashed or
was killed can leave behind even after it has stopped.
-ledger paths are resolved for Linux and other POSIX hosts; Windows rooted and drive-relative paths are not handled.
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
	allowPartial := fs.Bool("allow-partial", false,
		"build the invoice even when retention has deleted records of the period, and mark it partial")
	if err := parseAll(fs, args); err != nil {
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
	in, err := readInputs(ledgers, exports)
	if err != nil {
		return err
	}
	build := usageledger.BuildInvoice
	if *allowPartial {
		build = usageledger.BuildPartialInvoice
	}
	inv, err := build(in, *tenant, from, to)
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
	throughSeq := fs.Int64("through-seq", 0, "compare only rows with a seq up to this; absent means no bound, "+
		"and equal to -after-seq compares no row, for an idle interval")
	tenant := fs.String("tenant", "", "compare only this tenant's rows and series")
	format := fs.String("format", formatText, "text or json")
	if err := parseAll(fs, args); err != nil {
		return err
	}
	// One process's counters describe one file, so a second input could only be compared against the wrong counters.
	if len(ledgers)+len(exports) != 1 {
		return errors.New("give exactly one -ledger or -export")
	}
	if *metricsPath == "" {
		return errors.New("-metrics is required")
	}
	// An explicit -through-seq 0 is a bound like any other, so whether the flag was given is read from the flag set.
	var bound *int64
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "through-seq" {
			bound = throughSeq
		}
	})
	if *afterSeq < 0 || (bound != nil && *bound < *afterSeq) {
		return errors.New("-after-seq must be non-negative and -through-seq at least -after-seq")
	}
	if err := checkFormat(*format); err != nil {
		return err
	}
	counters, err := readScrape(*metricsPath)
	if err != nil {
		return err
	}
	opt := usageledger.ReconcileOptions{AfterSeq: *afterSeq, ThroughSeq: bound, Tenant: *tenant}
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
	in, err := readInputs(ledgers, exports)
	if err != nil {
		return err
	}
	rec, err := usageledger.Reconcile(in, counters, opt)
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

// parseAll parses the flags and refuses anything left over.
// The flag package stops at the first argument that is not a flag, so "-tenant a b -to x" would silently drop -to.
func parseAll(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q; every input is a flag", fs.Arg(0))
	}
	return nil
}

// readInputs reads every ledger and export.
// Every row is held in memory, because duplicates are looked for across all of them; the cost is stated in the help.
func readInputs(ledgers, exports paths) (usageledger.Ledgers, error) {
	var in usageledger.Ledgers
	if len(ledgers)+len(exports) == 0 {
		return in, errors.New("give at least one -ledger or -export")
	}
	for _, p := range ledgers {
		// The ledger is opened read-only: the gateway's Open would initialise a file that is not yet a ledger and then
		// report that it held no usage.
		s, err := usageledger.OpenForRead(p)
		if err != nil {
			return in, err
		}
		r, err := usageledger.ReadStore(context.Background(), s, nil)
		_ = s.Close()
		if err != nil {
			return in, fmt.Errorf("read usage ledger %s: %w", p, err)
		}
		in.Add(r)
	}
	for _, p := range exports {
		f, err := os.Open(p)
		if err != nil {
			return in, err
		}
		r, err := usageledger.ReadExport(f)
		_ = f.Close()
		if err != nil {
			return in, fmt.Errorf("%s: %w", p, err)
		}
		in.Add(r)
	}
	return in, nil
}
