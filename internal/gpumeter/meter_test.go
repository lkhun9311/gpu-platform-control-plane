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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// The eight tests below are the ones the design registers, numbered as it numbers them.

var teamA = Attribution{Tenant: "team-a"}

// 1. Effective request: an init container larger than the regular containers' sum sets the count.
func TestEffectiveRequestTakesALargerInitContainer(t *testing.T) {
	p := gpuPod("ns-a", "p", "uid-1", 1, 0)
	p.Spec.Containers = append(p.Spec.Containers, gpuContainer("side", 1))
	p.Spec.InitContainers = []corev1.Container{gpuContainer("warm", 4), gpuContainer("small", 1)}
	if got := EffectiveGPURequest(p, DefaultResource); got != 4 {
		t.Fatalf("effective request = %d, want 4: the scheduler reserves the largest init container when it exceeds the regular sum", got)
	}

	// And the regular sum wins when it is the larger.
	p.Spec.InitContainers = []corev1.Container{gpuContainer("warm", 1)}
	if got := EffectiveGPURequest(p, DefaultResource); got != 2 {
		t.Fatalf("effective request = %d, want the regular sum 2", got)
	}

	// The count reaches the ledger, not only the helper.
	p.Spec.InitContainers = []corev1.Container{gpuContainer("warm", 4)}
	r := newRig(t, policy("pa", "team-a", "ns-a"), p)
	r.pollAt(10)
	ivs := r.intervals()
	if len(ivs) != 1 || ivs[0].GPUs != 4 {
		t.Fatalf("ledger rows = %+v, want one row holding 4 GPUs", ivs)
	}
}

// Amended rule 1: a sidecar init container (restartPolicy Always) runs beside the regular containers and beside
// every init container after it, so it is added to both terms.
func TestEffectiveRequestCountsGPUSidecars(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	sidecar := gpuContainer("sidecar", 1)
	sidecar.RestartPolicy = &always

	p := gpuPod("ns-a", "p", "uid-1", 1, 0)
	p.Spec.InitContainers = []corev1.Container{sidecar}
	if got := EffectiveGPURequest(p, DefaultResource); got != 2 {
		t.Fatalf("effective request = %d, want 2: the sidecar holds its device beside the regular container", got)
	}

	// The init container after the sidecar initialises while the sidecar runs: 2 + 1 exceeds the regular 1 + 1.
	p.Spec.InitContainers = []corev1.Container{sidecar, gpuContainer("warm", 2)}
	if got := EffectiveGPURequest(p, DefaultResource); got != 3 {
		t.Fatalf("effective request = %d, want 3", got)
	}

	// An init container before the sidecar does not run beside it.
	p.Spec.InitContainers = []corev1.Container{gpuContainer("warm", 2), sidecar}
	if got := EffectiveGPURequest(p, DefaultResource); got != 2 {
		t.Fatalf("effective request = %d, want 2", got)
	}
}

// 2. A pod with restarted containers yields one interval from the first start to the last finish.
func TestRestartedContainersStayOneInterval(t *testing.T) {
	t.Run("a restart seen across lists keeps the first start", func(t *testing.T) {
		// The container ran [10, 20], [30, 40] and [50, 60].
		// The final status carries only the last two runs, so the first start survives only in the ledger.
		p := gpuPod("ns-a", "p", "uid-1", 2, 10)
		r := newRig(t, policy("pa", "team-a", "ns-a"), p)
		r.pollAt(15)

		q := p.DeepCopy()
		q.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 2,
			LastTerminationState: terminated(30, 40), State: running("main", 50).State}}
		r.update(q)
		r.pollAt(55)

		q.Status.Phase = corev1.PodSucceeded
		q.Status.ContainerStatuses[0].State = terminated(50, 60)
		r.update(q)
		r.pollAt(65)

		ivs := r.intervals()
		if len(ivs) != 1 {
			t.Fatalf("ledger rows = %d, want one interval for one pod", len(ivs))
		}
		if iv := ivs[0]; iv.State != StateObserved || !iv.Start.Equal(at(10)) || !iv.End.Equal(at(60)) {
			t.Fatalf("interval = %s [%s, %s], want observed [10s, 60s]", iv.State, iv.Start, iv.End)
		}
		if u := usageOf(t, r.usage(0, 100), teamA); u.Exact != gs(2*50) || u.Observed != 1 {
			t.Fatalf("exact = %s over %d intervals, want 100 over 1", u.Exact, u.Observed)
		}
	})

	t.Run("a restart before the first list is read from the last state", func(t *testing.T) {
		p := gpuPod("ns-a", "p", "uid-1", 1, 0)
		p.Status.Phase = corev1.PodFailed
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1,
			LastTerminationState: terminated(10, 20), State: terminated(30, 45)}}
		r := newRig(t, policy("pa", "team-a", "ns-a"), p)
		r.pollAt(50)
		ivs := r.intervals()
		if len(ivs) != 1 || !ivs[0].Start.Equal(at(10)) || !ivs[0].End.Equal(at(45)) {
			t.Fatalf("ledger rows = %+v, want one interval [10s, 45s]", ivs)
		}
	})
}

// 3. Period clipping: an interval crossing `to` contributes only the part inside, and two adjacent periods sum to
// the whole.
func TestPeriodClippingSplitsAnIntervalAcrossAdjacentPeriods(t *testing.T) {
	p := gpuPod("ns-a", "p", "uid-1", 3, 100)
	r := newRig(t, policy("pa", "team-a", "ns-a"), finish(p, 100, 400))
	r.pollAt(500)

	first := usageOf(t, r.usage(0, 250), teamA)
	second := usageOf(t, r.usage(250, 1000), teamA)
	whole := usageOf(t, r.usage(0, 1000), teamA)
	if first.Exact != gs(3*150) {
		t.Fatalf("[0, 250) exact = %s, want 450: only the part inside the period counts", first.Exact)
	}
	if second.Exact != gs(3*150) {
		t.Fatalf("[250, 1000) exact = %s, want 450", second.Exact)
	}
	if first.Exact+second.Exact != whole.Exact || whole.Exact != gs(3*300) {
		t.Fatalf("adjacent periods %s + %s do not add up to the whole %s (want 900)", first.Exact, second.Exact, whole.Exact)
	}
	// The interval lies wholly outside a period before it.
	if us := r.usage(0, 100); len(us) != 0 {
		t.Fatalf("[0, 100) = %+v, want nothing: the pod started at its end", us)
	}
}

// 4. An open interval is provisional and absent from the exact total.
func TestOpenIntervalIsProvisionalAndNotExact(t *testing.T) {
	r := newRig(t, policy("pa", "team-a", "ns-a"), gpuPod("ns-a", "p", "uid-1", 2, 100))
	r.pollAt(150)

	u := usageOf(t, r.usage(0, 300), teamA)
	if u.Exact != 0 || u.Observed != 0 {
		t.Fatalf("exact = %s over %d, want 0: a running pod's end is not known", u.Exact, u.Observed)
	}
	if u.Provisional != gs(2*50) || u.Open != 1 {
		t.Fatalf("provisional = %s over %d, want 100 over 1: clipped at now, which is before the period's end", u.Provisional, u.Open)
	}

	// A period that ends before now is clipped at its own end.
	if u := usageOf(t, r.usage(0, 120), teamA); u.Provisional != gs(2*20) {
		t.Fatalf("[0, 120) provisional = %s, want 40", u.Provisional)
	}
}

// Amended: a period whose end is in the future counts an open interval only up to now, and later reads grow with the
// clock rather than starting at the period's end.
func TestOpenIntervalStopsAtNowWhenThePeriodEndsInTheFuture(t *testing.T) {
	r := newRig(t, policy("pa", "team-a", "ns-a"), gpuPod("ns-a", "p", "uid-1", 3, 100))
	r.pollAt(110)
	day := 86_400

	r.clock.SetTime(at(130))
	if u := usageOf(t, r.usage(0, day), teamA); u.Provisional != gs(3*30) {
		t.Fatalf("provisional at 130s = %s, want 90: nothing after now was held", u.Provisional)
	}
	r.clock.SetTime(at(160))
	if u := usageOf(t, r.usage(0, day), teamA); u.Provisional != gs(3*60) {
		t.Fatalf("provisional at 160s = %s, want 180", u.Provisional)
	}
	// A period that starts before now holds only the time from its start to now.
	if u := usageOf(t, r.usage(150, day), teamA); u.Provisional != gs(3*10) {
		t.Fatalf("[150s, 1d) provisional = %s, want 30", u.Provisional)
	}
}

// 5. A pod that disappears while running becomes `unobserved_end`, absent from the exact total and present in the
// list-time estimate (amended after review: list time is not a bound).
func TestPodGoneWhileRunningIsAListTimeEstimateOnly(t *testing.T) {
	p := gpuPod("ns-a", "p", "uid-1", 2, 100)
	r := newRig(t, policy("pa", "team-a", "ns-a"), p)
	r.pollAt(130)
	r.pollAt(145)
	if err := r.client.Delete(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if res := r.pollAt(160); res.Gone != 1 {
		t.Fatalf("poll reported %d gone, want 1", res.Gone)
	}

	ivs := r.intervals()
	if len(ivs) != 1 || ivs[0].State != StateUnobservedEnd || !ivs[0].LastSeenRunning.Equal(at(145)) {
		t.Fatalf("ledger rows = %+v, want one unobserved_end last seen at 145s", ivs)
	}
	u := usageOf(t, r.usage(0, 1000), teamA)
	if u.Exact != 0 || u.Provisional != 0 {
		t.Fatalf("exact = %s, provisional = %s; a pod whose end was never seen belongs in neither", u.Exact, u.Provisional)
	}
	if u.EstimateListTime != gs(2*45) || u.UnobservedEnd != 1 {
		t.Fatalf("estimate = %s over %d, want 90 over 1: start to the last list that saw it running", u.EstimateListTime, u.UnobservedEnd)
	}
}

// 6. A re-list after a restart does not double the total.
func TestReListAfterRestartDoesNotDouble(t *testing.T) {
	done := finish(gpuPod("ns-a", "done", "uid-1", 2, 0), 10, 70)
	live := gpuPod("ns-a", "live", "uid-2", 1, 20)
	r := newRig(t, policy("pa", "team-a", "ns-a"), done, live)
	r.pollAt(80)
	// The period ends at the first poll, so the clock moving on does not change what it holds.
	before := usageOf(t, r.usage(0, 80), teamA)

	// A restarted operator opens the same file and lists the same pods.
	if err := r.store.Close(); err != nil {
		t.Fatal(err)
	}
	r.open()
	r.pollAt(90)
	r.pollAt(95)

	if n := len(r.intervals()); n != 2 {
		t.Fatalf("ledger rows = %d after re-listing, want 2", n)
	}
	after := usageOf(t, r.usage(0, 80), teamA)
	if after != before || after.Exact != gs(2*60) || after.Provisional != gs(1*60) {
		t.Fatalf("after restart %+v, before %+v; want exact 120 and provisional 60 both times", after, before)
	}
}

// 7. A namespace without a policy, and one claimed twice, are unattributed with their reasons.
func TestUnclaimedAndDoublyClaimedNamespacesAreUnattributed(t *testing.T) {
	r := newRig(t,
		policy("pa", "team-a", "ns-a"),
		policy("pb1", "team-b", "ns-shared"),
		policy("pb2", "team-c", "ns-shared"),
		finish(gpuPod("ns-a", "a", "uid-a", 1, 0), 0, 10),
		finish(gpuPod("ns-free", "f", "uid-f", 1, 0), 0, 20),
		finish(gpuPod("ns-shared", "s", "uid-s", 1, 0), 0, 30),
	)
	r.pollAt(40)
	us := r.usage(0, 100)
	if len(us) != 3 {
		t.Fatalf("usage rows = %+v, want three: team-a and two unattributed reasons", us)
	}
	if u := usageOf(t, us, teamA); u.Exact != gs(10) {
		t.Fatalf("team-a exact = %s, want 10", u.Exact)
	}
	if u := usageOf(t, us, Attribution{Unattributed: ReasonNoPolicy}); u.Exact != gs(20) {
		t.Fatalf("no-policy exact = %s, want 20", u.Exact)
	}
	if u := usageOf(t, us, Attribution{Unattributed: ReasonMultiplePolicies}); u.Exact != gs(30) {
		t.Fatalf("multiple-policies exact = %s, want 30", u.Exact)
	}
	for _, u := range us {
		if u.Tenant == "team-b" || u.Tenant == "team-c" {
			t.Fatalf("a doubly claimed namespace was billed to %q", u.Tenant)
		}
	}
}

// 8. A pod with no GPU request is not recorded.
func TestPodWithoutGPURequestIsNotRecorded(t *testing.T) {
	cpu := gpuPod("ns-a", "cpu", "uid-cpu", 0, 0)
	other := gpuPod("ns-a", "other", "uid-other", 0, 0)
	other.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
		"amd.com/gpu": resource.MustParse("1")}
	r := newRig(t, policy("pa", "team-a", "ns-a"), cpu, other)
	res := r.pollAt(10)
	if n := len(r.intervals()); n != 0 {
		t.Fatalf("ledger rows = %d, want 0 for pods that request no %s", n, DefaultResource)
	}
	if res.Skipped[SkipNoGPU] != 2 {
		t.Fatalf("skipped = %v, want 2 as %s", res.Skipped, SkipNoGPU)
	}
}
