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
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/ledger"
)

// These pin the rules the design gained after review, before any run.

// Amended rule: only the final runs of the regular containers say when a pod ended.
func TestAnEndWithoutFinalRunEvidenceIsUnknownAndStopsAccruing(t *testing.T) {
	t.Run("an init container's finish does not stand in for the main container's", func(t *testing.T) {
		p := gpuPod("ns-a", "p", "uid-1", 1, 6)
		p.Spec.InitContainers = []corev1.Container{{Name: "init"}}
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init", State: terminated(0, 5)}}
		r := newRig(t, policy("pa", "team-a", "ns-a"), p)
		r.pollAt(20)

		// The main container ended with ContainerStatusUnknown, which carries no finish time.
		q := p.DeepCopy()
		q.Status.Phase = corev1.PodFailed
		q.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			Reason: "ContainerStatusUnknown", StartedAt: mt(6)}}
		r.update(q)
		r.pollAt(30)

		ivs := r.intervals()
		if len(ivs) != 1 || ivs[0].State != StateEndUnknown {
			t.Fatalf("ledger rows = %+v, want one end_unknown row", ivs)
		}
		// The clock runs on long after the pod was seen terminal, and nothing more accrues.
		r.clock.SetTime(at(100_000))
		u := usageOf(t, r.usage(0, 200_000), teamA)
		if u.Exact != 0 || u.Provisional != 0 {
			t.Fatalf("exact = %s, provisional = %s; an unknown end is neither", u.Exact, u.Provisional)
		}
		// The init container started at 0s and the last list that saw the pod running began at 20s.
		if u.EndUnknown != 1 || u.EstimateListTime != gs(1*20) {
			t.Fatalf("end unknown = %d with estimate %s, want 1 with 20: start to the last list that saw it running",
				u.EndUnknown, u.EstimateListTime)
		}

		// A finish written later still closes the row as observed.
		q.Status.ContainerStatuses[0].State = terminated(6, 25)
		r.update(q)
		r.pollAt(100_010)
		if ivs := r.intervals(); ivs[0].State != StateObserved || !ivs[0].End.Equal(at(25)) {
			t.Fatalf("after the finish was written: %+v, want observed ending at 25s", ivs[0])
		}
	})

	t.Run("a previous run's finish does not stand in for the final run's", func(t *testing.T) {
		p := gpuPod("ns-a", "p", "uid-1", 1, 0)
		p.Status.Phase = corev1.PodFailed
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1,
			LastTerminationState: terminated(6, 10),
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
		r := newRig(t, policy("pa", "team-a", "ns-a"), p)
		r.pollAt(50)
		if ivs := r.intervals(); len(ivs) != 1 || ivs[0].State != StateEndUnknown {
			t.Fatalf("ledger rows = %+v, want end_unknown: the final run's finish is not shown", ivs)
		}
		if u := usageOf(t, r.usage(0, 100), teamA); u.Exact != 0 || u.EstimateListTime != 0 || u.EndUnknown != 1 {
			t.Fatalf("usage = %+v, want no exact time and no estimate for a pod never seen running", u)
		}
	})
}

// Amended rule: a first sighting that shows lost runs keeps the interval out of the exact total.
func TestAFirstSightingWithLostRunsIsStartIncomplete(t *testing.T) {
	lost := gpuPod("ns-a", "lost", "uid-lost", 2, 0)
	lost.Status.Phase = corev1.PodSucceeded
	lost.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 2,
		LastTerminationState: terminated(30, 40), State: terminated(50, 60)}}
	noLast := gpuPod("ns-a", "nolast", "uid-nolast", 1, 0)
	noLast.Status.Phase = corev1.PodSucceeded
	noLast.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1, State: terminated(50, 60)}}
	whole := gpuPod("ns-a", "whole", "uid-whole", 1, 0)
	whole.Status.Phase = corev1.PodSucceeded
	whole.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1,
		LastTerminationState: terminated(30, 40), State: terminated(50, 60)}}
	r := newRig(t, policy("pa", "team-a", "ns-a"), lost, noLast, whole)
	r.pollAt(70)

	u := usageOf(t, r.usage(0, 100), teamA)
	if u.Exact != gs(1*30) || u.Observed != 1 {
		t.Fatalf("exact = %s over %d, want 30 over 1: only the pod whose runs are all shown", u.Exact, u.Observed)
	}
	if u.StartIncomplete != gs(2*30+1*10) || u.StartIncompleteCount != 2 {
		t.Fatalf("start incomplete = %s over %d, want 70 over 2", u.StartIncomplete, u.StartIncompleteCount)
	}
}

// Amended rule: the tenant is the one resolved when the row was first written, and a change is flagged.
func TestAPolicyChangeIsFlaggedAndMovesNoTime(t *testing.T) {
	p := gpuPod("ns-a", "p", "uid-1", 2, 10)
	pa := policy("pa", "team-a", "ns-a")
	r := newRig(t, pa, p)
	r.pollAt(20)

	if err := r.client.Delete(context.Background(), pa); err != nil {
		t.Fatal(err)
	}
	if err := r.client.Create(context.Background(), policy("pb", "team-b", "ns-a")); err != nil {
		t.Fatal(err)
	}
	r.pollAt(30)
	r.update(finish(p, 10, 40))
	r.pollAt(50)

	us := r.usage(0, 100)
	if len(us) != 1 {
		t.Fatalf("usage = %+v, want team-a alone", us)
	}
	if u := usageOf(t, us, teamA); u.Exact != gs(2*30) || u.PolicyChanged != 1 {
		t.Fatalf("team-a = %+v, want exact 60 and one policy change", u)
	}
}

// Amended rule: a ledger is bound to the resource it was created for.
func TestALedgerRefusesAnotherResource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	s, err := Open(path, DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := Open(path, "amd.com/gpu"); err == nil || !strings.Contains(err.Error(), "meters nvidia.com/gpu") {
		t.Fatalf("Open with another resource = %v, want a refusal naming the bound one", err)
	}
	r, err := OpenForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if r.Resource() != DefaultResource {
		t.Fatalf("resource = %q, want %q", r.Resource(), DefaultResource)
	}
}

func TestValidateResourceAcceptsOnlyExtendedResources(t *testing.T) {
	for _, ok := range []corev1.ResourceName{DefaultResource, "amd.com/gpu", "example.com/mig-1g.10gb"} {
		if err := ValidateResource(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []corev1.ResourceName{"cpu", "memory", "hugepages-2Mi", "requests.nvidia.com/gpu",
		"kubernetes.io/gpu", "example.com/has space", ""} {
		if err := ValidateResource(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := Open(filepath.Join(t.TempDir(), "m.db"), "cpu"); err == nil {
		t.Error("Open accepted cpu")
	}
}

// pagingReader serves pod lists in pages of the requested size, as the apiserver does, and can fail one page.
type pagingReader struct {
	client.Reader
	failPage int
	pages    int
}

func (p *pagingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	pods, ok := list.(*corev1.PodList)
	if !ok {
		return p.Reader.List(ctx, list, opts...)
	}
	o := (&client.ListOptions{}).ApplyOptions(opts)
	var all corev1.PodList
	if err := p.Reader.List(ctx, &all); err != nil {
		return err
	}
	p.pages++
	if p.pages == p.failPage {
		return errors.New("the continue token expired")
	}
	start := 0
	if o.Continue != "" {
		start, _ = strconv.Atoi(o.Continue)
	}
	end := min(start+int(o.Limit), len(all.Items))
	pods.Items = all.Items[start:end]
	pods.Continue = ""
	if end < len(all.Items) {
		pods.Continue = strconv.Itoa(end)
	}
	return nil
}

func TestThePodListIsPagedAndAppliedOnlyWhenComplete(t *testing.T) {
	objs := []client.Object{policy("pa", "team-a", "ns-a")}
	for i := range 5 {
		objs = append(objs, gpuPod("ns-a", "p"+strconv.Itoa(i), "uid-"+strconv.Itoa(i), 1, 10))
	}
	r := newRig(t, objs...)
	pr := &pagingReader{Reader: r.client}
	r.meter.Reader, r.meter.PageSize = pr, 2
	r.pollAt(20)
	if n := len(r.intervals()); n != 5 || pr.pages != 3 {
		t.Fatalf("rows = %d over %d pages, want 5 over 3", n, pr.pages)
	}

	// A list that fails on its second page records nothing, and in particular closes nothing as gone.
	pr.pages, pr.failPage = 0, 2
	r.clock.SetTime(at(30))
	if _, err := r.meter.Poll(context.Background()); err == nil {
		t.Fatal("a list that failed part way was accepted")
	}
	for _, iv := range r.intervals() {
		if iv.State != StateOpen || !iv.LastSeenRunning.Equal(at(20)) {
			t.Fatalf("row %+v changed after a failed list", iv)
		}
	}
}

func TestAnotherKindOfLedgerIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workload-runs.db")
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if _, err := Open(path, DefaultResource); err == nil || !strings.Contains(err.Error(), "not a gpu meter ledger") {
		t.Fatalf("Open(workload-runs ledger) = %v, want a refusal", err)
	}
	if _, err := OpenForRead(path); err == nil || !strings.Contains(err.Error(), "not a gpu meter ledger") {
		t.Fatalf("OpenForRead(workload-runs ledger) = %v, want a refusal", err)
	}
}

func TestIntervalsSelectsTenantAndPeriodInTheQuery(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "m.db"), DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	b := Attribution{Tenant: "team-b"}
	obs := []Observation{
		{UID: "old", Namespace: "ns-a", Name: "old", Attribution: teamA, GPUs: 1, Start: at(0), End: at(10), Terminal: true},
		{UID: "in", Namespace: "ns-a", Name: "in", Attribution: teamA, GPUs: 1, Start: at(0), End: at(200), Terminal: true},
		{UID: "other", Namespace: "ns-b", Name: "other", Attribution: b, GPUs: 1, Start: at(0), End: at(200), Terminal: true},
	}
	if _, err := s.Apply(context.Background(), at(300), obs, nil); err != nil {
		t.Fatal(err)
	}
	ivs, err := s.Intervals(context.Background(), at(100), at(400), "team-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(ivs) != 1 || ivs[0].UID != "in" {
		t.Fatalf("intervals = %+v, want only the team-a row that overlaps the period", ivs)
	}
	if _, err := s.Intervals(context.Background(), at(0), time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), ""); !errors.Is(err, ErrUnrepresentable) {
		t.Fatalf("a year-9999 bound = %v, want ErrUnrepresentable", err)
	}
}

func TestALedgerPathIsReadLiterally(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meter?backup#1%41.db")
	s, err := Open(path, DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the ledger was not created at the literal path: %v", err)
	}
	r, err := OpenForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
}

func TestTheGoneSweepUsesThePartialIndex(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "m.db"), DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN SELECT uid FROM gpu_intervals WHERE state = 'open'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "gpu_intervals_open") {
		t.Fatalf("plan = %q, want the partial index on open rows", plan)
	}
}

// Two replicas opening one fresh file must both succeed, because the schema is created under the write lock.
func TestConcurrentOpensOfAFreshLedgerBothSucceed(t *testing.T) {
	for round := range 5 {
		path := filepath.Join(t.TempDir(), "m.db")
		var wg sync.WaitGroup
		errs := make([]error, 6)
		for i := range errs {
			wg.Go(func() {
				s, err := Open(path, DefaultResource)
				if err == nil {
					err = s.Close()
				}
				errs[i] = err
			})
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d opener %d: %v", round, i, err)
			}
		}
	}
}

// Amended rule: overhead counts, because the scheduler reserves it on the node.
func TestRuntimeOverheadIsPartOfTheEffectiveRequest(t *testing.T) {
	p := gpuPod("ns-a", "p", "uid-1", 1, 0)
	p.Spec.Overhead = corev1.ResourceList{DefaultResource: resource.MustParse("1")}
	if got := EffectiveGPURequest(p, DefaultResource); got != 2 {
		t.Fatalf("effective request = %d, want 2 with one device of overhead", got)
	}
}
