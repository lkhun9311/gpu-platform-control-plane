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

package gpumeter

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// Meter lists GPU pods every Interval and records their held intervals in Store.
//
// It lists rather than watches because the operator's role may list pods cluster-wide and may not watch them, and
// the timestamps it reads are the kubelet's, so the polling period does not limit their precision.
type Meter struct {
	// Reader must read the apiserver directly.
	// A cached reader would start a cluster-wide pod informer, which needs the watch the role does not grant.
	Reader client.Reader
	// Store is the ledger, and the resource it was created for is the one metered.
	Store    *Store
	Interval time.Duration
	Clock    clock.PassiveClock
	// PageSize bounds how many pods one list response carries; zero means DefaultPageSize.
	PageSize int64
}

// DefaultPageSize keeps one page of full pod objects far below the operator's memory limit.
const DefaultPageSize = 500

// NeedLeaderElection keeps one replica writing, because two would race to close each other's intervals.
func (m *Meter) NeedLeaderElection() bool { return true }

// Start polls until ctx ends.
// A failed poll is logged and retried at the next tick rather than stopping the manager, because the rows already
// written stay correct and the next list recovers whatever this one missed except pods that came and went.
func (m *Meter) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("gpumeter")
	ticker := time.NewTicker(m.Interval)
	defer ticker.Stop()
	for {
		res, err := m.Poll(ctx)
		if err != nil {
			log.Error(err, "GPU meter poll failed; nothing from this list was recorded")
		} else {
			log.V(1).Info("GPU meter poll", "upserted", res.Upserted, "gone", res.Gone, "skipped", res.Skipped,
				"unstartedRuns", res.UnstartedRuns)
			if len(res.Refused) > 0 {
				// Louder than the poll line, because a refused row is a pod whose time is missing from the ledger.
				log.Error(nil, "GPU meter ledger refused pods; the rest of the list was recorded", "pods", res.Refused)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// PollResult is what one poll recorded.
type PollResult struct {
	ApplyResult
	// Skipped counts listed pods that produced no observation, by reason.
	Skipped map[Skip]int
	// UnstartedRuns counts the container runs of GPU pods that ended without starting, which carry no time.
	UnstartedRuns int
}

// Poll lists the policies and the pods once and records what they show.
func (m *Meter) Poll(ctx context.Context) (PollResult, error) {
	res := PollResult{Skipped: map[Skip]int{}}
	// Taken before the first request, so it is no later than any page's answer.
	// It is list time, not anything the kubelet wrote, which is why the time it ends is reported as an estimate.
	listedAt := m.Clock.Now()

	// Without the policies every pod would be recorded as unattributed, which is a wrong answer rather than a
	// missing one, so a failed policy list records nothing.
	var policies platformv1.GPUQuotaPolicyList
	if err := m.Reader.List(ctx, &policies); err != nil {
		return res, fmt.Errorf("list GPUQuotaPolicies: %w", err)
	}
	attr := NewAttributor(policies.Items)

	// Pages are read until the list is complete, and only UIDs and observations are kept between them.
	// Nothing is applied from a list that fails part way, because the sweep would read every pod on the missing
	// pages as gone.
	pageSize := m.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	resource := m.Store.Resource()
	listed := map[string]bool{}
	var obs []Observation
	cont := ""
	for {
		var pods corev1.PodList
		if err := m.Reader.List(ctx, &pods, client.Limit(pageSize), client.Continue(cont)); err != nil {
			return res, fmt.Errorf("list pods: %w", err)
		}
		// Taken after the page's answer, so nothing the page shows happened later.
		answeredBy := m.Clock.Now()
		for i := range pods.Items {
			p := &pods.Items[i]
			listed[string(p.UID)] = true
			o, skip := Observe(p, resource, attr)
			o.AnsweredBy = answeredBy
			// Counted for a skipped pod too: one whose every run failed to start is skipped as not started.
			if skip != SkipNoGPU {
				res.UnstartedRuns += unstartedRuns(p)
			}
			if skip != SkipNone {
				res.Skipped[skip]++
				// A pod that ran and cannot be timed still goes to the ledger, as a pod it has no interval for.
				if o.Unplaceable != "" {
					obs = append(obs, o)
				}
				continue
			}
			obs = append(obs, o)
		}
		if cont = pods.Continue; cont == "" {
			break
		}
	}
	applied, err := m.Store.ApplyAnswered(ctx, listedAt, m.Clock.Now(), obs, listed)
	if err != nil {
		return res, err
	}
	res.ApplyResult = applied
	return res, nil
}
