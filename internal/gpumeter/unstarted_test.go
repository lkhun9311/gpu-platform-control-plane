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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// epochStart is the start a status carries for a container the runtime could not start.
var epochStart = metav1.Unix(0, 0)

func startError() *corev1.ContainerStateTerminated {
	return &corev1.ContainerStateTerminated{Reason: "StartError", ExitCode: 128, StartedAt: epochStart, FinishedAt: mt(5)}
}

// One pod whose container never started must not stop the meter from recording the other pods of the list.
// Mutation that must turn this red: read any non-zero start in earliestStart again.
func TestAContainerThatNeverStartedDoesNotVoidThePoll(t *testing.T) {
	good := gpuPod("ns-a", "trainer", "uid-good", 2, 10)
	failed := &corev1.Pod{
		Namespace: "ns-b", Name: "broken", UID: types.UID("uid-bad"),
		Spec: corev1.PodSpec{Containers: []corev1.Container{gpuContainer("main", 1)}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{
			{Name: "main", State: corev1.ContainerState{Terminated: startError()}}}},
	}
	// A crash-looping container keeps the failed start in its last termination, beside a real run before it.
	looping := gpuPod("ns-b", "looping", "uid-loop", 1, 20)
	looping.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "main", RestartCount: 1,
		State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: mt(20)}},
		LastTerminationState: corev1.ContainerState{Terminated: startError()},
	}}
	// A pod still retrying after a failed start is skipped as not started, and its failed run is counted all the same.
	retrying := gpuPod("ns-b", "retrying", "uid-retry", 1, 0)
	retrying.Status.Phase = corev1.PodPending
	retrying.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "main", RestartCount: 1,
		State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: startError()},
	}}
	r := newRig(t, policy("a", "tenant-a", "ns-a"), policy("b", "tenant-b", "ns-b"), good, failed, looping, retrying)

	r.clock.SetTime(at(30))
	res, err := r.meter.Poll(context.Background())
	if err != nil {
		t.Fatalf("poll failed, so nothing from this list was recorded: %v", err)
	}
	if res.UnstartedRuns != 3 {
		t.Errorf("UnstartedRuns = %d, want the three runs that never started counted", res.UnstartedRuns)
	}
	got := map[string]Interval{}
	for _, iv := range r.intervals() {
		got[iv.UID] = iv
	}
	if _, ok := got["uid-good"]; !ok {
		t.Errorf("the other tenant's running pod was not recorded: %+v", got)
	}
	// The pod that never started held no time, so it has no row.
	if iv, ok := got["uid-bad"]; ok {
		t.Errorf("a pod that never started has a row: %+v", iv)
	}
	if iv := got["uid-loop"]; !iv.Start.Equal(at(20)) {
		t.Errorf("the looping pod starts at %s, want its real start at 20s and not 1970", iv.Start)
	}
}

// A pod that only failed to start used no GPU, so it must leave no record that refuses its windows once it is gone.
// An attempt the status does not account for may have held devices, whatever the other containers show.
// Mutations that turn this red: record any pod with a run and no start again, or count a running container at the epoch as shown.
func TestAPodIsUnplacedOnlyForAnAttemptItsStatusDoesNotAccountFor(t *testing.T) {
	waiting := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	failed := corev1.ContainerState{Terminated: startError()}
	noStart := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: mt(5)}}
	once := corev1.ContainerStatus{Name: "main", State: waiting, LastTerminationState: failed}
	for name, tc := range map[string]struct {
		init, main []corev1.ContainerStatus
		want       Skip
	}{
		"one failed start, waiting":             {nil, []corev1.ContainerStatus{once}, SkipNotStarted},
		"two failed starts, both shown":         {nil, []corev1.ContainerStatus{{Name: "main", RestartCount: 1, State: failed, LastTerminationState: failed}}, SkipNotStarted},
		"failed init container, main untouched": {[]corev1.ContainerStatus{once}, []corev1.ContainerStatus{{Name: "main"}}, SkipNotStarted},
		"an earlier attempt not shown":          {nil, []corev1.ContainerStatus{{Name: "main", RestartCount: 1, State: waiting, LastTerminationState: failed}}, SkipStartLost},
		"a finish without a start":              {nil, []corev1.ContainerStatus{{Name: "main", State: waiting, LastTerminationState: noStart}}, SkipStartLost},
		"a second container lost its start":     {nil, []corev1.ContainerStatus{once, {Name: "side", State: noStart}}, SkipStartLost},
		"running since the epoch": {nil, []corev1.ContainerStatus{{Name: "main",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: epochStart}}}}, SkipStartLost},
	} {
		t.Run(name, func(t *testing.T) {
			p := gpuPod("ns-a", "p", "uid-1", 1, 0)
			p.Status.Phase = corev1.PodPending
			p.CreationTimestamp = mt(1)
			p.Status.InitContainerStatuses, p.Status.ContainerStatuses = tc.init, tc.main
			r := newRig(t, policy("a", "team-a", "ns-a"), p)
			res := r.pollAt(10)
			want := 0
			if tc.want == SkipStartLost {
				want = 1
			}
			if res.Skipped[tc.want] != 1 || res.Unplaced != want {
				t.Fatalf("skipped %v unplaced %d, want %s and %d", res.Skipped, res.Unplaced, tc.want, want)
			}
		})
	}
}

// A row the ledger's own constraints refuse is left out and named, and the rest of the list is recorded.
// Mutation that must turn this red: return the constraint error from Apply as before.
func TestApplyRecordsTheRestOfAListWhenTheLedgerRefusesOneRow(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	a := Attribution{Tenant: "tenant-a"}
	obs := []Observation{
		{UID: "u1", Namespace: "ns-a", Name: "before", Attribution: a, GPUs: 1, Start: at(1)},
		// A start at the epoch is not the zero time, so it reaches the insert, and the ledger refuses a start of 0.
		{UID: "u2", Namespace: "ns-a", Name: "refused", Attribution: a, GPUs: 1, Start: epochStart.Time},
		{UID: "u3", Namespace: "ns-a", Name: "after", Attribution: a, GPUs: 1, Start: at(3)},
	}
	res, err := r.store.Apply(ctx, at(10), obs, map[string]bool{"u1": true, "u2": true, "u3": true})
	if err != nil {
		t.Fatalf("one refused row voided the list: %v", err)
	}
	if res.Upserted != 2 || len(res.Refused) != 1 || !strings.Contains(res.Refused[0], "ns-a/refused (u2)") {
		t.Fatalf("upserted %d refused %v, want 2 recorded and u2 named", res.Upserted, res.Refused)
	}
	if n := len(r.intervals()); n != 2 {
		t.Fatalf("the ledger holds %d rows, want the two around the refused one", n)
	}
	// A list with a refused row is not a complete one, so it does not become the ledger's last complete list.
	if at, ok, err := r.store.LastCompleteList(ctx); err != nil || ok {
		t.Fatalf("a list with a refused row was recorded as complete at %s (err %v)", at, err)
	}
	// Two refusals in one list leave no savepoint behind for the commit to trip on.
	obs[2].Start = epochStart.Time
	if res, err = r.store.Apply(ctx, at(20), obs, map[string]bool{"u1": true, "u2": true, "u3": true}); err != nil || len(res.Refused) != 2 {
		t.Fatalf("second list: refused %v err %v, want two refusals and no error", res.Refused, err)
	}
}

// The ledger names the latest list it recorded in full, and a list that failed does not move it.
// Mutation that must turn this red: drop the meter_meta write from Apply.
func TestTheLedgerNamesItsLastCompleteList(t *testing.T) {
	r := newRig(t, policy("a", "tenant-a", "ns-a"), gpuPod("ns-a", "trainer", "uid-good", 1, 10))
	ctx := context.Background()
	if _, ok, err := r.store.LastCompleteList(ctx); err != nil || ok {
		t.Fatalf("a ledger no list was written to names one: ok=%v err=%v", ok, err)
	}
	r.clock.SetTime(at(30))
	if _, err := r.meter.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	r.clock.SetTime(at(45))
	if _, err := r.meter.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	got, ok, err := r.store.LastCompleteList(ctx)
	if err != nil || !ok || !got.Equal(at(45)) {
		t.Fatalf("last complete list = %s ok=%v err=%v, want the list at 45s", got, ok, err)
	}
}
