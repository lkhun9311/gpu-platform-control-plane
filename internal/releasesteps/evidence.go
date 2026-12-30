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

package releasesteps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

// GatewayReplica is one gateway Pod whose process runs.
type GatewayReplica struct {
	Pod, UID string
	// URL is where its metrics are read, and empty when the Pod has no address.
	URL string
}

// scrapeTimeout bounds one replica, so one that hangs does not take the others' time.
const scrapeTimeout = 3 * time.Second

// GatewayEvidence reads the counts of a cohort from every gateway replica.
//
// The counts live in each gateway process and nowhere else.
// So a cohort is whole only when every process that could have counted a pick of it is read: the ones that ran when it was opened, and the ones that run now.
// A process that is gone took its counts with it, and what is left then shows a failure at most.
type GatewayEvidence struct {
	// Replicas lists every gateway replica that runs, whether it can be read or not.
	Replicas func(context.Context) ([]GatewayReplica, error)
	// Scrape opens one replica's metrics.
	Scrape func(context.Context, GatewayReplica) (io.ReadCloser, error)

	mu sync.Mutex
	// last is what each process reported at the reading before, by backend, process and epoch.
	last map[string]map[string]PickCounts
}

// UnreadProcess stands in a process name for the start time of a replica that was listed and gave no answer.
// No start time reads like it, so it is never the name of a process that was read.
const UnreadProcess = "unread"

// ProcessID names one gateway process: its Pod and the time it began.
// A container that restarts keeps the Pod and gets another time, so its counts are not taken for the old ones.
func ProcessID(podUID, startText string) string { return podUID + "@" + startText }

// Evidence reads the counts of the backend in each of the epochs.
//
// witnessed is the processes on record for the cohort that is judged.
// A row is Partial when a replica could not be read, when a witnessed process is not among those read, when none was witnessed, or when a count is lower than the same process gave before.
// It is Back as well in the last case, which is the one a later reading cannot mend.
// FailedBy names the failed picks of each process that was read.
// It is Left only when every replica was read and each says it credits a later epoch of the same release.
// CoveredSince is the latest start of any process read, so one that began inside the cohort shows there.
func (g *GatewayEvidence) Evidence(ctx context.Context, namespace, model, backendUID string, epochs, witnessed []string) (Reading, error) {
	replicas, err := g.Replicas(ctx)
	if err != nil {
		return Reading{}, fmt.Errorf("list the gateway replicas: %w", err)
	}
	read := make([]*ProcessCounts, len(replicas))
	var wg sync.WaitGroup
	for i, r := range replicas {
		wg.Go(func() {
			if p, err := g.scrape(ctx, r); err == nil {
				read[i] = &p
			}
		})
	}
	wg.Wait()
	out := Reading{Whole: len(replicas) > 0}
	var covered time.Time
	ids := make([]string, len(replicas))
	for i, p := range read {
		if p == nil {
			out.Whole = false
			// It goes on the reading by its Pod, so that the cohort is held to a process nobody could ask.
			if replicas[i].UID != "" {
				out.Gateways = append(out.Gateways, ProcessID(replicas[i].UID, UnreadProcess))
			}
			continue
		}
		ids[i] = ProcessID(replicas[i].UID, p.StartText)
		out.Gateways = append(out.Gateways, ids[i])
		if p.Start.After(covered) {
			covered = p.Start
		}
	}
	slices.Sort(out.Gateways)
	// Two replicas under one name would be one process counted twice, or two that cannot be told apart.
	if len(slices.Compact(slices.Clone(out.Gateways))) != len(out.Gateways) {
		return Reading{}, errors.New("two gateway replicas answered as one process")
	}
	kept := len(witnessed) > 0 && !slices.ContainsFunc(witnessed, func(w string) bool { return !witnessRead(w, ids) })
	now := map[string]PickCounts{}
	g.mu.Lock()
	defer g.mu.Unlock()
	before := g.last[namespace+"/"+backendUID]
	for _, epoch := range epochs {
		row := Evidence{Epoch: epoch, Backend: backendUID, Left: out.Whole, Partial: !out.Whole || !kept}
		if out.Whole {
			row.CoveredSince = covered
		}
		for i, p := range read {
			if p == nil {
				continue
			}
			if !slices.ContainsFunc(p.Current[ModelKey{Namespace: namespace, Model: model}], func(cur string) bool { return laterOf(cur, epoch) }) {
				row.Left = false
			}
			c := p.Picks[PickKey{Namespace: namespace, UID: backendUID, Epoch: epoch}]
			// Kept by process as well, so that the record can hold each process to the failures it reported.
			if row.FailedBy == nil {
				row.FailedBy = map[string]int64{}
			}
			row.FailedBy[ids[i]] = c.Failed
			row.Started, row.OK, row.Failed, row.Unjudged = row.Started+c.Started, row.OK+c.OK, row.Failed+c.Failed, row.Unjudged+c.Unjudged
			// A count only rises while its process lives, so a lower one is a row the process dropped.
			was := before[ids[i]+"/"+epoch]
			if c.Started < was.Started || c.OK < was.OK || c.Failed < was.Failed || c.Unjudged < was.Unjudged {
				row.Partial, row.Back = true, true
				c = was
			}
			now[ids[i]+"/"+epoch] = c
		}
		out.Rows = append(out.Rows, row)
		// A process that was not read this time is still held to what it said before.
		// Without this a count that went back across a look that failed would be compared with nothing.
		for k, was := range before {
			if _, read := now[k]; !read && strings.HasSuffix(k, "/"+epoch) {
				now[k] = was
			}
		}
	}
	if g.last == nil {
		g.last = map[string]map[string]PickCounts{}
	}
	if len(epochs) > 0 {
		g.last[namespace+"/"+backendUID] = now
	}
	return out, nil
}

func (g *GatewayEvidence) scrape(ctx context.Context, r GatewayReplica) (ProcessCounts, error) {
	if r.UID == "" || r.URL == "" {
		return ProcessCounts{}, fmt.Errorf("gateway replica %s has no address to read", r.Pod)
	}
	ctx, cancel := context.WithTimeout(ctx, scrapeTimeout)
	defer cancel()
	body, err := g.Scrape(ctx, r)
	if err != nil {
		return ProcessCounts{}, err
	}
	defer func() { _ = body.Close() }()
	return ParseStepScrape(body)
}

// witnessRead reports whether a process on a cohort's record is among those read now.
//
// A name that ends in UnreadProcess is a replica that gave no answer when it was put on record.
// Any process of that Pod stands for it: an older one brings the counts that were missing, and a newer one shows in CoveredSince.
func witnessRead(w string, ids []string) bool {
	if uid, unread := strings.CutSuffix(w, "@"+UnreadProcess); unread {
		return slices.ContainsFunc(ids, func(id string) bool { return id != "" && strings.HasPrefix(id, uid+"@") })
	}
	return slices.Contains(ids, w)
}

// Remembered is how many backends the reader keeps earlier counts of.
func (g *GatewayEvidence) Remembered() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.last)
}

// Forget drops what is remembered of a backend, for a release that is over.
func (g *GatewayEvidence) Forget(namespace, backendUID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.last, namespace+"/"+backendUID)
}
