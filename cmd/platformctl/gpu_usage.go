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
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"k8s.io/utils/clock"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpumeter"
)

// gpuUsage prints each tenant's GPU-seconds in [from, to) from the GPU meter's ledger.
//
// The three figures stay in separate columns because they are different kinds of evidence, and a single total would
// present the provisional and the lower-bound time as if they had been measured.
//
// clk supplies now, which bounds the provisional column, so that a test can fix it.
func gpuUsage(args []string, out io.Writer, clk clock.PassiveClock) error {
	fs := flag.NewFlagSet("gpu-usage", flag.ContinueOnError)
	path := fs.String("ledger", "", "path to an existing GPU meter ledger (required)")
	fromS := fs.String("from", "", "start of the period, RFC 3339, inclusive (required)")
	toS := fs.String("to", "", "end of the period, RFC 3339, exclusive (required)")
	tenant := fs.String("tenant", "", "only this tenant; empty means every tenant and the unattributed rows")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *path == "" {
		return errors.New("-ledger is required")
	}
	// No default period either, for the reason -ledger has none: a figure for a period nobody named is not an answer
	// to anyone's question.
	if *fromS == "" || *toS == "" {
		return errors.New("-from and -to are required")
	}
	from, err := time.Parse(time.RFC3339Nano, *fromS)
	if err != nil {
		return fmt.Errorf("-from: %w", err)
	}
	to, err := time.Parse(time.RFC3339Nano, *toS)
	if err != nil {
		return fmt.Errorf("-to: %w", err)
	}
	if !from.Before(to) {
		return fmt.Errorf("-from %s is not before -to %s", *fromS, *toS)
	}

	store, err := gpumeter.OpenForRead(*path)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	ivs, err := store.Intervals(context.Background(), to)
	if err != nil {
		return err
	}
	usage, err := gpumeter.Summarize(ivs, from, to, clk.Now())
	if err != nil {
		return err
	}
	if *tenant != "" {
		kept := usage[:0]
		for _, u := range usage {
			if u.Tenant == *tenant {
				kept = append(kept, u)
			}
		}
		usage = kept
	}

	_, _ = fmt.Fprintf(out, "GPU-seconds in [%s, %s)\n", from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano))
	if len(usage) == 0 {
		// Said out loud, because empty output reads the same as a command that did not run.
		_, _ = fmt.Fprintf(out, "no GPU intervals in %s overlap this period", *path)
		if *tenant != "" {
			_, _ = fmt.Fprintf(out, " for tenant %s", *tenant)
		}
		_, _ = fmt.Fprintln(out)
		return nil
	}
	// tabwriter keeps the first write error and Flush returns it, so the per-row results are not lost by being dropped.
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "TENANT\tEXACT\tOBSERVED\tPROVISIONAL\tOPEN\tLOWER_BOUND\tUNOBSERVED_END")
	for _, u := range usage {
		name := u.Tenant
		if u.Unattributed != "" {
			name = "(unattributed: " + u.Unattributed + ")"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%d\t%s\t%d\n",
			name, u.Exact, u.Observed, u.Provisional, u.Open, u.LowerBound, u.UnobservedEnd)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	_, err = fmt.Fprint(out, gpuUsageNotes)
	return err
}

// gpuUsageNotes travels with every table, because each column means something a bare number does not say.
const gpuUsageNotes = `
EXACT        observed intervals: first container start to last container finish, as the kubelet wrote them.
PROVISIONAL  pods still running when last listed, clipped at the period's end or now, whichever is earlier; not a measurement.
LOWER_BOUND  pods gone before a terminal phase was seen, counted to the last list that saw them running.
Every column leaves out the time before a pod's first container started, such as an image pull, so each undercounts.
A pod created and deleted between two of the meter's lists is not recorded at all.
`
