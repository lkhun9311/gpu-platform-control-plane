package gateway_test

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/bench"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// maxLoadMismatches is how many decisions per cell may read another X-Routing-Load than the one recorded.
const maxLoadMismatches = 2

// studyDir is the 2026-12-08 prefix routing run's committed evidence.
var studyDir = filepath.Join("..", "..", "hack", "prefix-route", "2026-12-08-gpu-case", "prefix-route-study")

// replayDecision is one routing decision of a run, with the state the replay reconstructed for it.
type replayDecision struct {
	row                  bench.RawRow
	chain                gateway.ReplayChain
	outstanding, pending map[string]int
}

// TestPendingPrefillCounterfactual asks, for every routing decision of the four cells the run measured, what
// PendingPrefill would have chosen on the state that decision actually saw, and counts where that differs from what
// the arm chose.
//
// It is a one-step counterfactual: the state is the run's own, built from what each arm really did, so a changed
// decision is counted and its consequences are not followed.
// It says nothing about latency.
//
// The state is rebuilt from the rows: a request sent earlier is outstanding until its end, and pending prefill
// until its first token, or its end when it had none.
// The prefix index is rebuilt by recording each request's prompt on the backend it went to, in send order, which is
// what PrefixAffinity's gateway did and what PendingPrefill's would have known.
// Client timestamps stand in for the gateway's, so the reconstruction is checked against what the gateway itself
// reported: the X-Routing-Load counts, PrefixAffinity's match, and each arm's own policy rerun on the same state.
func TestPendingPrefillCounterfactual(t *testing.T) {
	if _, err := os.Stat(studyDir); err != nil {
		t.Skipf("the study evidence is not in this tree: %v", err)
	}
	for _, cell := range []string{"shared-941-LeastQueue", "shared-941-PrefixAffinity", "shared-942-LeastQueue",
		"shared-942-PrefixAffinity"} {
		decisions, backends := reconstruct(t, cell)
		arm := decisions[0].row.Arm
		var (
			loadSame, matchSame, matchSeen, ownSame, ownTied int
			same, changed, tied                              int
			changedBy                                        = map[string]int{}
		)
		for _, d := range decisions {
			x := gateway.NewReplayRouter(backends...)
			replayIndex(x, decisions, d)
			if load := loadOf(d, backends); load == d.row.RoutingLoad {
				loadSame++
			}
			_, best, own := x.Choices(arm, d.chain, d.row.EstInputTokens, d.outstanding, d.pending)
			if arm == platformv1.RoutingPolicyPrefixAffinity {
				matchSeen++
				if fmt.Sprintf("%d/%d", best, d.chain.Len()) == d.row.RoutingMatch {
					matchSame++
				}
			}
			switch {
			case len(own) > 1 && slices.Contains(own, d.row.RoutedBackend):
				ownTied++
			case len(own) == 1 && own[0] == d.row.RoutedBackend:
				ownSame++
			default:
				t.Errorf("%s request %d: the arm's own policy chooses %v on the reconstructed state, and the arm chose %s",
					cell, d.row.Index, own, d.row.RoutedBackend)
			}
			pReason, _, picks := x.Choices(platformv1.RoutingPolicyPendingPrefill, d.chain, d.row.EstInputTokens, d.outstanding, d.pending)
			switch {
			case !slices.Contains(picks, d.row.RoutedBackend):
				changed++
				changedBy[pReason]++
			case len(picks) > 1:
				tied++
			default:
				same++
			}
		}
		n := len(decisions)
		t.Logf("%s: %d decisions; PendingPrefill would choose differently in %d (by its reason %v), the same in %d, "+
			"and on a tie including the arm's choice in %d", cell, n, changed, changedBy, same, tied)
		t.Logf("%s reconstruction: X-Routing-Load reproduced %d/%d; the arm's own policy reproduced its choice in %d "+
			"and tied over it in %d of %d; PrefixAffinity's match reproduced %d/%d", cell, loadSame, n, ownSame, ownTied, n,
			matchSame, matchSeen)
		// The counts above are only a counterfactual of the run if the state they were read from is the run's.
		// A load mismatch is allowed, at most two a cell as measured, because client stamps and the gateway's differ by
		// the transport time, and a request ending inside that window is counted on the other side of the decision.
		if n-loadSame > maxLoadMismatches {
			t.Errorf("%s: X-Routing-Load reproduced %d of %d, more than %d mismatches", cell, loadSame, n, maxLoadMismatches)
		}
		if matchSame != matchSeen {
			t.Errorf("%s: PrefixAffinity's match reproduced %d of %d", cell, matchSame, matchSeen)
		}
	}

	// The two decisions the change was written for, read from the rows rather than from the description of them.
	decisions, backends := reconstruct(t, "shared-942-PrefixAffinity")
	for _, tc := range []struct {
		index  int
		reason string
	}{{13, "prefix_none"}, {18, "prefix_escape"}} {
		i := slices.IndexFunc(decisions, func(d replayDecision) bool { return d.row.Index == tc.index })
		d := decisions[i]
		x := gateway.NewReplayRouter(backends...)
		replayIndex(x, decisions, d)
		reason, best, picks := x.Choices(platformv1.RoutingPolicyPendingPrefill, d.chain, d.row.EstInputTokens, d.outstanding, d.pending)
		t.Logf("shared-942-PrefixAffinity request %d: the arm chose %s for %s at load %s, match %s; reconstructed "+
			"outstanding %v, pending %v; PendingPrefill chooses %v for %s with %d matched", tc.index, d.row.RoutedBackend,
			d.row.RoutingReason, d.row.RoutingLoad, d.row.RoutingMatch, d.outstanding, d.pending, picks, reason, best)
		if reason != tc.reason || len(picks) != 1 || picks[0] == d.row.RoutedBackend {
			t.Errorf("request %d: PendingPrefill chose %v for %s, want the other backend for %s", tc.index, picks, reason, tc.reason)
		}
	}
}

// reconstruct reads a cell's rows and trace and returns its routed decisions in send order with the state each saw,
// and the backends the cell routed to.
func reconstruct(t *testing.T, cell string) ([]replayDecision, []string) {
	t.Helper()
	f, err := os.Open(filepath.Join(studyDir, "cells", cell, "raw.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	rows, err := bench.ReadRawRows(bufio.NewReader(f))
	if err != nil {
		t.Fatal(err)
	}
	traceName := cell[:strings.LastIndex(cell, "-")]
	trace, err := bench.ReadTraceFileVerified(filepath.Join(studyDir, "traces", traceName+".jsonl"), rows[0].TraceChecksum)
	if err != nil {
		t.Fatal(err)
	}
	// The prompts are regenerated from the trace, which is only the run's prompts if this binary's corpus is the one
	// the run sent.
	manifest, err := os.ReadFile(filepath.Join(studyDir, "traces", traceName+".manifest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(manifest), "promptCorpusSHA: "+bench.PromptCorpusSHA256+"\n") {
		t.Fatalf("%s was sent from another prompt corpus than this binary's %s", traceName, bench.PromptCorpusSHA256)
	}
	byIndex := map[int]bench.TraceRow{}
	for _, tr := range trace {
		byIndex[tr.Index] = tr
	}
	var routed []bench.RawRow
	seen := map[string]bool{}
	for _, r := range rows {
		if r.RoutedBackend == "" || r.SendUnixNanos == 0 {
			continue
		}
		routed = append(routed, r)
		seen[r.RoutedBackend] = true
	}
	if len(routed) != len(rows) {
		t.Logf("%s: %d of %d rows carry no routing decision and are left out", cell, len(rows)-len(routed), len(rows))
	}
	slices.SortStableFunc(routed, func(a, b bench.RawRow) int { return cmp.Compare(a.SendUnixNanos, b.SendUnixNanos) })
	backends := make([]string, 0, len(seen))
	for b := range seen {
		backends = append(backends, b)
	}
	slices.Sort(backends)

	x := gateway.NewReplayRouter(backends...)
	chains := make([]gateway.ReplayChain, len(routed))
	charges := make([]int, len(routed))
	out := make([]replayDecision, len(routed))
	for i, r := range routed {
		tr, ok := byIndex[r.Index]
		if !ok {
			t.Fatalf("%s row %d is not in the trace", cell, r.Index)
		}
		body, err := json.Marshal(map[string]any{"messages": []map[string]string{{"role": "user", "content": bench.PromptForRow(tr)}}})
		if err != nil {
			t.Fatal(err)
		}
		chains[i] = x.Chain(r.Tenant, "m", body)
		// What PendingPrefill would have charged this request on the backend the arm sent it to.
		charges[i] = x.Charge(r.RoutedBackend, chains[i], r.EstInputTokens)
		x.Record(r.RoutedBackend, chains[i])
		d := replayDecision{row: r, chain: chains[i], outstanding: map[string]int{}, pending: map[string]int{}}
		for _, b := range backends {
			d.outstanding[b], d.pending[b] = 0, 0
		}
		for j := range i {
			p := routed[j]
			end := p.EndUnixNanos
			if end == 0 {
				end = p.ReturnedUnixNanos
			}
			if end > r.SendUnixNanos {
				d.outstanding[p.RoutedBackend]++
			}
			first := p.FirstTokenUnixNanos
			if first == 0 {
				first = end
			}
			if first > r.SendUnixNanos {
				d.pending[p.RoutedBackend] += charges[j]
			}
		}
		out[i] = d
	}
	return out, backends
}

// replayIndex rebuilds in x the prefix index as it stood when d was decided: every earlier prompt recorded where it
// went.
func replayIndex(x *gateway.ReplayRouter, decisions []replayDecision, d replayDecision) {
	for _, p := range decisions {
		if p.row.Index == d.row.Index {
			return
		}
		x.Record(p.row.RoutedBackend, p.chain)
	}
}

// loadOf is the X-Routing-Load the reconstructed state gives for d's chosen backend.
func loadOf(d replayDecision, backends []string) string {
	least := -1
	for _, b := range backends {
		if least < 0 || d.outstanding[b] < least {
			least = d.outstanding[b]
		}
	}
	return strconv.Itoa(d.outstanding[d.row.RoutedBackend]) + "/" + strconv.Itoa(least)
}
