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
// Command sloledger answers the streaming objectives from request records, offline.
//
//	sloledger score [-gateway FILE]... [-client FILE [-client-meta FILE]] [-budget FILE]
//	sloledger replay -namespace NS [-step 1m] [-prometheus3] POD=FILE...
//
// score joins the gateway's request records with a client's rows and prints, for each objective, what was good, bad, excluded and unknown,
// the loss as a lower and an upper bound, and MET, MISSED or NO RESULT.
// With -budget it also writes the budget state a release policy reads.
// It exits 0 only when every objective is met, 2 when the state is spent or unknown, and 1 when the records cannot be read.
//
// replay builds the counters each gateway process exported from its record file and evaluates the burn alerts of
// config/prometheus/gateway_slo_rules.yaml on every step, printing when each fired and recovered.
// A FILE whose name ends in .gz is read through gzip.
//
// The design is docs/superpowers/specs/2026-12-29-streaming-slo-ledger-design.md.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/sloledger"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

const (
	exitOK = iota
	exitUnusable
	exitFrozen
)

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: sloledger score|replay ...")
		return exitUnusable
	}
	var err error
	code := exitOK
	switch args[0] {
	case "score":
		code, err = score(args[1:], stdout, stderr)
	case "replay":
		err = replay(args[1:], stdout, stderr)
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "sloledger:", err)
		return exitUnusable
	}
	return code
}

type paths []string

func (p *paths) String() string     { return strings.Join(*p, ",") }
func (p *paths) Set(v string) error { *p = append(*p, v); return nil }

func readGateway(files []string) (*sloledger.GatewayRecords, error) {
	g := &sloledger.GatewayRecords{}
	for _, path := range files {
		f, err := sloledger.Open(path)
		if err != nil {
			return nil, err
		}
		err = g.Add(path, f)
		_ = f.Close()
		if err != nil {
			return nil, err
		}
	}
	return g, nil
}

func score(args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("score", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var gateways paths
	fs.Var(&gateways, "gateway", "a gateway request record file; may be given more than once")
	client := fs.String("client", "", "the rows of a client that lists every request it scheduled")
	meta := fs.String("client-meta", "", "the client's meta file, which says how many rows it wrote")
	budget := fs.String("budget", "", "write the budget state to this file")
	if err := fs.Parse(args); err != nil {
		return exitUnusable, err
	}
	if fs.NArg() > 0 {
		// A file after the flags would be left out without a word, and the answer would be of the other files only.
		return exitUnusable, fmt.Errorf("unexpected argument %q: every file is given by a flag", fs.Arg(0))
	}
	if *meta != "" && *client == "" {
		return exitUnusable, errors.New("-client-meta needs -client")
	}
	if len(gateways) == 0 && *client == "" {
		return exitUnusable, errors.New("score needs -gateway, -client or both")
	}
	var gw *sloledger.GatewayRecords
	if len(gateways) > 0 {
		var err error
		if gw, err = readGateway(gateways); err != nil {
			return exitUnusable, err
		}
	}
	var rows *sloledger.ClientRecords
	if *client != "" {
		f, err := sloledger.Open(*client)
		if err != nil {
			return exitUnusable, err
		}
		defer func() { _ = f.Close() }()
		var m io.Reader
		if *meta != "" {
			mf, err := os.Open(*meta)
			if err != nil {
				return exitUnusable, err
			}
			defer func() { _ = mf.Close() }()
			m = mf
		}
		if rows, err = sloledger.ReadClient(*client, f, m); err != nil {
			return exitUnusable, err
		}
	}
	b := sloledger.Score(gw, rows).Budget()
	report(stdout, b)
	if *budget != "" {
		out, err := json.MarshalIndent(b, "", "  ")
		if err != nil {
			return exitUnusable, err
		}
		if err := os.WriteFile(*budget, append(out, '\n'), 0o644); err != nil {
			return exitUnusable, err
		}
	}
	if b.Freeze {
		return exitFrozen, nil
	}
	return exitOK, nil
}

func report(w io.Writer, b sloledger.Budget) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	p("requests: %d\n\n", b.Requests)
	p("%-14s %7s %8s %8s %9s %8s  %-22s %s\n", "objective", "target", "good", "bad", "excluded", "unknown", "loss, lower to upper", "result")
	for _, o := range b.Objectives {
		loss := "nothing counted"
		if o.LossLower != nil {
			loss = fmt.Sprintf("%.4f%% to %.4f%%", *o.LossLower*100, *o.LossUpper*100)
		}
		p("%-14s %6.1f%% %8d %8d %9d %8d  %-22s %s\n", o.Name, float64(o.TargetPermille)/10, o.Good, o.Bad, o.Excluded, o.Unknown, loss, o.Result)
	}
	counts := func(title string, m map[string]int) {
		if len(m) == 0 {
			return
		}
		p("\n%s\n", title)
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p("  %8d  %s\n", m[k], k)
		}
	}
	counts("why the requests have their verdicts", b.Reasons)
	counts("in the records and in no objective", b.Outside)
	for _, m := range b.EvidenceMissing {
		p("\nevidence missing: %s\n", m)
	}
	p("\nbudget state: %s, freeze %t\n", b.State, b.Freeze)
}

func replay(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	namespace := fs.String("namespace", "", "the namespace label of the series")
	step := fs.Duration("step", time.Minute, "the scrape and evaluation interval")
	p3 := fs.Bool("prometheus3", false, "leave the sample at the start of a range out of it, as Prometheus 3 does")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *namespace == "" || fs.NArg() == 0 {
		return errors.New("replay needs -namespace and at least one POD=FILE")
	}
	var procs []sloledger.Process
	for _, arg := range fs.Args() {
		pod, path, ok := strings.Cut(arg, "=")
		if !ok || pod == "" || path == "" {
			return fmt.Errorf("%q is not POD=FILE", arg)
		}
		g, err := readGateway([]string{path})
		if err != nil {
			return err
		}
		if g.Truncated {
			_, _ = fmt.Fprintf(stderr, "sloledger: %s ends inside a line; the replay uses the lines before it\n", path)
		}
		procs = append(procs, sloledger.Process{Pod: pod, Records: g})
	}
	cfg := sloledger.ReplayConfig{Namespace: *namespace, Step: *step, LeftOpen: *p3}
	series, err := sloledger.BuildSeries(procs, cfg)
	if err != nil {
		return err
	}
	firings := sloledger.Replay(series, cfg)
	_, _ = fmt.Fprintf(stdout, "%d series, %d firings\n", len(series), len(firings))
	for _, f := range firings {
		recovered := "still firing at the last evaluation"
		if f.Recovered != 0 {
			recovered = stamp(f.Recovered)
		}
		_, _ = fmt.Fprintf(stdout, "%s namespace=%s model=%s fired=%s recovered=%s\n", f.Alert, f.Namespace, f.Model, stamp(f.Fired), recovered)
	}
	return nil
}

// stamp writes an evaluation time with its milliseconds.
// A step may be any whole number of them, and a time cut to the second would name an evaluation that never ran.
func stamp(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z07:00")
}
