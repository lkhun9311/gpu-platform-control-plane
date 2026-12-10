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
	Reader   client.Reader
	Store    *Store
	Resource corev1.ResourceName
	Interval time.Duration
	Clock    clock.PassiveClock
}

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
			log.V(1).Info("GPU meter poll", "upserted", res.Upserted, "gone", res.Gone, "skipped", res.Skipped)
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
}

// Poll lists the policies and the pods once and records what they show.
func (m *Meter) Poll(ctx context.Context) (PollResult, error) {
	res := PollResult{Skipped: map[Skip]int{}}
	// Taken before either list, so that every pod in the answer was alive at this moment or later.
	listedAt := m.Clock.Now()

	// Without the policies every pod would be recorded as unattributed, which is a wrong answer rather than a
	// missing one, so a failed policy list records nothing.
	var policies platformv1.GPUQuotaPolicyList
	if err := m.Reader.List(ctx, &policies); err != nil {
		return res, fmt.Errorf("list GPUQuotaPolicies: %w", err)
	}
	attr := NewAttributor(policies.Items)

	var pods corev1.PodList
	if err := m.Reader.List(ctx, &pods); err != nil {
		return res, fmt.Errorf("list pods: %w", err)
	}
	listed := make(map[string]bool, len(pods.Items))
	var obs []Observation
	for i := range pods.Items {
		p := &pods.Items[i]
		listed[string(p.UID)] = true
		o, skip := Observe(p, m.Resource, attr)
		if skip != SkipNone {
			res.Skipped[skip]++
			continue
		}
		obs = append(obs, o)
	}
	applied, err := m.Store.Apply(ctx, listedAt, obs, listed)
	if err != nil {
		return res, err
	}
	res.ApplyResult = applied
	return res, nil
}
