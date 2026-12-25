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
// The figures stay in separate columns because they are different kinds of evidence, and a single total would
// present provisional and estimated time as if it had been measured.
//
// clk supplies now, which caps the provisional column, so that a test can fix it.
func gpuUsage(args []string, out io.Writer, clk clock.PassiveClock) error {
	fs := flag.NewFlagSet("gpu-usage", flag.ContinueOnError)
	path := fs.String("ledger", "", "path to an existing GPU meter ledger (required)")
	fromS := fs.String("from", "", "start of the period, RFC 3339, inclusive (required)")
	toS := fs.String("to", "", "end of the period, RFC 3339, exclusive (required)")
	tenant := fs.String("tenant", "", "only this tenant; empty means every tenant and the unattributed rows")
	staleAfter := fs.Duration("stale-after", 5*time.Minute,
		"warn when pods are counted as still running and the meter's last complete list is older than this")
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
	// Read before the rows, so a list the meter commits in between can only make the rows newer than the time shown.
	// The other order could show a fresh list time beside rows read before it, and hide a stale one.
	lastList, haveLastList, err := store.LastCompleteList(context.Background())
	if err != nil {
		return err
	}
	// The tenant and the period are selected in the query, so other tenants' rows and old history are never loaded
	// and cannot make this tenant's answer fail.
	ivs, err := store.Intervals(context.Background(), from, to, *tenant)
	if err != nil {
		return err
	}
	now := clk.Now()
	usage, err := gpumeter.Summarize(ivs, from, to, now)
	if err != nil {
		return err
	}

	// The report is built in memory and written once, so a failed write is returned on every path, the empty one
	// included.
	var b bytes.Buffer
	fmt.Fprintf(&b, "GPU-seconds of %s in [%s, %s)\n", store.Resource(),
		from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano))
	if haveLastList {
		fmt.Fprintf(&b, "last complete list of the meter: %s\n", lastList.Format(time.RFC3339Nano))
	} else {
		fmt.Fprintf(&b, "last complete list of the meter: not recorded in this ledger\n")
	}
	// PROVISIONAL runs to now on the word of the last list that showed the pod running, so a meter that stopped, or
	// one that cannot record the pod any more, keeps adding to it.
	// The figure is left as the design defines it; what is added is the one fact that lets a reader doubt it.
	// Each open pod is judged by its own last sighting, because a later list can be complete for every pod but it.
	end := earlier(now, to)
	stale, oldest := 0, end
	for _, iv := range ivs {
		if iv.State == gpumeter.StateOpen && end.Sub(iv.LastSeenRunning) > *staleAfter {
			stale++
			oldest = earlier(oldest, iv.LastSeenRunning)
		}
	}
	if stale > 0 {
		fmt.Fprintf(&b, "WARNING: %d open pod(s) are counted up to %s, and the oldest was last listed as running %s before that; "+
			"PROVISIONAL after a pod's last list is not backed by any list\n",
			stale, end.UTC().Format(time.RFC3339Nano), end.Sub(oldest).Round(time.Second))
	}
	if len(usage) == 0 {
		// Said out loud, because empty output reads the same as a command that did not run.
		fmt.Fprintf(&b, "no GPU intervals in %s overlap this period", *path)
		if *tenant != "" {
			fmt.Fprintf(&b, " for tenant %s", *tenant)
		}
		b.WriteString("\n")
	} else {
		w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "TENANT\tEXACT\tOBSERVED\tSTART_INCOMPLETE\tSTARTS_LOST\tPROVISIONAL\tOPEN\t"+
			"ESTIMATE_LIST_TIME\tUNOBSERVED_END\tEND_UNKNOWN\tPOLICY_CHANGED")
		for _, u := range usage {
			name := u.Tenant
			if u.Unattributed != "" {
				name = "(unattributed: " + u.Unattributed + ")"
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%d\t%s\t%d\t%s\t%d\t%d\t%d\n",
				name, u.Exact, u.Observed, u.StartIncomplete, u.StartIncompleteCount, u.Provisional, u.Open,
				u.EstimateListTime, u.UnobservedEnd, u.EndUnknown, u.PolicyChanged)
		}
		// Writes to a bytes.Buffer cannot fail, so Flush is the only error the table can raise.
		if err := w.Flush(); err != nil {
			return err
		}
		b.WriteString(gpuUsageNotes)
	}
	_, err = out.Write(b.Bytes())
	return err
}

// earlier is the earlier of two times.
func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// gpuUsageNotes travels with every table, because each column means something a bare number does not say.
const gpuUsageNotes = `
EXACT               observed intervals whose first start is known: first container start to the last finish of the
                    regular containers' final runs, all as the kubelet wrote them. OBSERVED counts them.
START_INCOMPLETE    observed intervals whose earliest runs were lost from the pod status before the meter first saw
                    the pod; counted from the earliest start still shown, so they undercount. STARTS_LOST counts them.
PROVISIONAL         pods still running when last listed, clipped at the period's end or now, whichever is earlier;
                    not a measurement. OPEN counts them.
ESTIMATE_LIST_TIME  pods gone before a terminal phase was seen (UNOBSERVED_END), and terminal pods whose final finish
                    was not written (END_UNKNOWN), counted to the last list that saw them running. A list shows that
                    the pod object existed, not that it ran, so this can overstate as well as understate.
POLICY_CHANGED      intervals whose namespace later resolved to another tenant or none; their time stays with the
                    tenant they were first recorded under.
EXACT, START_INCOMPLETE and PROVISIONAL leave out the time before a pod's first container started, such as an image
pull. A pod created and deleted between two of the meter's lists is not recorded at all.
`
