package main

import (
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/queuelab"
)

// Two arms alternate and a third is taken as one block four hours later.
// A finding differences two arms, so the pair with the third arm never alternated and has to say so.
// Mutation that turns it red: pass the document's flag to every pair in compareRecords.
func TestAPairIsInterleavedOnlyByItsOwnRuns(t *testing.T) {
	floor := 1959 * int64(time.Millisecond)
	recs := []runRecord{
		cmpRec("r1", "A-honor", "self-completing", "2026-08-19T05:00:00Z", 41.0, floor),
		cmpRec("r2", "A-ignore", "self-completing", "2026-08-19T05:05:00Z", 0.0, floor),
		cmpRec("r3", "A-honor", "self-completing", "2026-08-19T05:10:00Z", 41.0, floor),
		cmpRec("r4", "A-ignore", "self-completing", "2026-08-19T05:15:00Z", 0.0, floor),
		cmpRec("r5", "N-ref", "self-completing", "2026-08-19T09:00:00Z", 20.0, floor),
		cmpRec("r6", "N-ref", "self-completing", "2026-08-19T09:05:00Z", 20.0, floor),
	}
	c, err := compareRecords(recs)
	if err != nil {
		t.Fatal(err)
	}
	if c.Interleaved {
		t.Error("the document says its arms interleave while one pair never alternated")
	}
	seen := 0
	for _, f := range c.Findings {
		if f.Quantity != "wastedGPUSeconds" {
			continue
		}
		seen++
		blocked := f.ArmA == "N-ref" || f.ArmB == "N-ref"
		if !f.Resolved {
			t.Fatalf("%s vs %s is not resolved, so the fixture does not exercise the mark", f.ArmA, f.ArmB)
		}
		if got := strings.Contains(f.Statement, "CONFOUNDED"); got != blocked {
			t.Errorf("%s vs %s: CONFOUNDED=%t, want %t: %s", f.ArmA, f.ArmB, got, blocked, f.Statement)
		}
	}
	if seen != 3 {
		t.Fatalf("%d waste findings, want one per pair of three arms", seen)
	}
	if out := renderComparison(c); !strings.Contains(out, "not every pair of arms alternated") || strings.Contains(out, "every difference below is confounded") {
		t.Errorf("the banner contradicts the unmarked pair:\n%s", out)
	}
}

// Start times are whole seconds, so two arms that share one have no order, and alternation must not be read out of the sort.
// Mutation that turns it red: drop the tie test in armsInterleaveBy.
func TestATieAcrossArmsIsNotAlternation(t *testing.T) {
	floor := 1959 * int64(time.Millisecond)
	recs := []runRecord{
		cmpRec("b1", "B", "self-completing", "2026-08-19T05:00:00Z", 0, floor),
		cmpRec("b2", "B", "self-completing", "2026-08-19T05:05:00Z", 0, floor),
		cmpRec("a1", "A", "self-completing", "2026-08-19T05:05:00Z", 41, floor),
		cmpRec("a2", "A", "self-completing", "2026-08-19T05:10:00Z", 41, floor),
	}
	for range 20 {
		if armsInterleave(recs) {
			t.Fatal("B, B, A, A with the middle two in one second was read as alternating")
		}
		recs[1], recs[2] = recs[2], recs[1]
	}
}

// One contributing run carries no resolution, so the pool has no floor and the 0 standing in for it is not one the mean can clear.
// Mutation that turns it red: drop b.Bounded from the Resolved rule in computeBaseline.
func TestAnUnboundedBaselineIsNotResolved(t *testing.T) {
	recs := []runRecord{
		nodeRec(withOwnerWait(cmpRec("gh1", "A-honor", "grace-bounded", "2026-08-20T05:00:00Z", 21.3, 0), 2.7), "w"),
		nodeRec(withOwnerWait(cmpRec("gh2", "A-honor", "grace-bounded", "2026-08-20T05:10:00Z", 21.3, 1876*int64(time.Millisecond)), 2.8), "w"),
	}
	b, err := computeBaseline(recs)
	if err != nil {
		t.Fatal(err)
	}
	if b.Bounded || b.Resolved {
		t.Fatalf("bounded=%t resolved=%t, want neither", b.Bounded, b.Resolved)
	}
	if strings.Contains(b.Statement, "floor of 0.000 s") || !strings.Contains(b.Statement, "UNBOUNDED") || strings.Contains(b.Statement, "must add its own floor") {
		t.Fatalf("the statement quotes a floor it does not have: %s", b.Statement)
	}
}

func stop(at int64, uid, reason string, iters, resumed *int) queuelab.LifecycleEvent {
	return queuelab.LifecycleEvent{ElapsedNs: at, Type: queuelab.EventAttemptStopped, Job: queuelab.VictimRow, ObjectUID: uid,
		Reason: reason, Iterations: iters, Resumed: resumed}
}

// A completed row's kept attempt restored what an earlier attempt did, so that work was credited and not discarded.
// The same ledger with a restart from zero discards it, and that difference is what the resume arm exists to move.
// Mutation that turns it red: do not subtract the kept attempt's resumed count in discardedIterations.
func TestDiscardedIterationsCreditsWhatTheKeptAttemptRestored(t *testing.T) {
	n := func(v int) *int { return &v }
	done := queuelab.LifecycleEvent{ElapsedNs: 31, Type: queuelab.EventCompleted, Job: queuelab.VictimRow}
	for _, c := range []struct {
		name   string
		events []queuelab.LifecycleEvent
		want   int
	}{
		{"resumed in full", []queuelab.LifecycleEvent{stop(10, "p1", queuelab.StopReasonFailed, n(1370), n(0)),
			stop(20, "p2", queuelab.StopReasonSucceeded, n(2698), n(1370)), done}, 0},
		{"began again", []queuelab.LifecycleEvent{stop(10, "p1", queuelab.StopReasonFailed, n(1370), n(0)),
			stop(20, "p2", queuelab.StopReasonSucceeded, n(2698), n(0)), done}, 1370},
		{"resumed from an older checkpoint", []queuelab.LifecycleEvent{stop(10, "p1", queuelab.StopReasonFailed, n(1370), n(0)),
			stop(20, "p2", queuelab.StopReasonSucceeded, n(2698), n(1000)), done}, 370},
		{"resumed twice", []queuelab.LifecycleEvent{stop(10, "p1", queuelab.StopReasonFailed, n(1370), n(0)),
			stop(20, "p2", queuelab.StopReasonFailed, n(2000), n(1370)), stop(30, "p3", queuelab.StopReasonSucceeded, n(2698), n(2000)), done}, 0},
		{"resumed and never completed", []queuelab.LifecycleEvent{stop(10, "p1", queuelab.StopReasonFailed, n(1370), n(0)),
			stop(20, "p2", queuelab.StopReasonFailed, n(2698), n(1370))}, 2698},
	} {
		got := discardedIterations(c.events)
		if got == nil || *got != c.want {
			t.Errorf("%s: discarded %v, want %d", c.name, got, c.want)
		}
	}
}

// A record of an earlier schema stored the figure its own build derived, which is checked and then replaced.
// Mutation that turns it red: hold every record to today's calculation, or report the stored figure.
func TestAnOlderRecordsDiscardedWorkIsCheckedByItsOwnRuleAndCorrected(t *testing.T) {
	n := func(v int) *int { return &v }
	events := []queuelab.LifecycleEvent{stop(10, "p1", queuelab.StopReasonFailed, n(1370), n(0)),
		stop(20, "p2", queuelab.StopReasonSucceeded, n(2698), n(1370)),
		{ElapsedNs: 31, Type: queuelab.EventCompleted, Job: queuelab.VictimRow}}
	if got := discardedIterationsBefore24(events); got == nil || *got != 1370 {
		t.Fatalf("the earlier calculation gives %v, want the 1370 a schema-23 build stored", got)
	}
	for _, c := range []struct{ version, want int }{{23, 0}, {24, 1370}} {
		r := runRecord{SchemaVersion: c.version, Events: events, Measurement: &measurement{DiscardedIterations: n(1370)}}
		correctDiscardedIterations(&r)
		if got := r.Measurement.DiscardedIterations; got == nil || *got != c.want {
			t.Errorf("schema %d: discarded %v, want %d", c.version, got, c.want)
		}
	}
}

// A row can be recorded complete while the stop of the attempt that completed it never arrived.
// The last stop is then a failed attempt's, and what the successful one restored is not known.
// Mutation that turns it red: subtract the last stop's resume point whatever its reason.
func TestDiscardedIterationsHasNoFigureWhenTheSuccessfulStopIsMissing(t *testing.T) {
	n := func(v int) *int { return &v }
	events := []queuelab.LifecycleEvent{stop(10, "p1", queuelab.StopReasonFailed, n(1370), n(0)),
		stop(20, "p2", queuelab.StopReasonFailed, n(2000), n(1370)),
		{ElapsedNs: 31, Type: queuelab.EventCompleted, Job: queuelab.VictimRow}}
	if got := discardedIterations(events); got != nil {
		t.Errorf("discarded %d, want no figure", *got)
	}
}

// The kept attempt is the last stop whether or not it left a count.
// When it left none the ledger cannot say whether it restored the earlier work, so the row has no figure instead of 0.
// Mutation that turns it red: choose the kept attempt among counted stops only.
func TestDiscardedIterationsHasNoFigureWhenTheKeptAttemptLeftNoCount(t *testing.T) {
	n := 1370
	events := []queuelab.LifecycleEvent{
		stop(10, "p1", queuelab.StopReasonFailed, &n, nil),
		stop(20, "p2", queuelab.StopReasonSucceeded, nil, nil),
		{ElapsedNs: 21, Type: queuelab.EventCompleted, Job: queuelab.VictimRow},
	}
	if got := discardedIterations(events); got != nil {
		t.Fatalf("discarded %d from a row whose kept attempt left no count", *got)
	}
}

// Kueue's manager Pod carries the same control-plane label and container name as this operator's.
// Mutation that turns it red: drop the name label test in operatorImageID.
func TestOperatorImageIDIgnoresTheKueueManager(t *testing.T) {
	mgr := func(ns, app, imageID string) corev1.Pod {
		p := corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "manager", ImageID: imageID}}}}
		p.Namespace, p.Name = ns, ns+"-manager"
		p.Labels = map[string]string{"control-plane": "controller-manager", "app.kubernetes.io/name": app}
		return p
	}
	kueue := mgr("kueue-system", "kueue", "registry.k8s.io/kueue/kueue@sha256:kkkk")
	a := mgr("gpu-platform-control-plane-system", "gpu-platform-control-plane", "example/controller@sha256:aaaa")
	b := mgr("gpu-platform-control-plane-system", "gpu-platform-control-plane", "example/controller@sha256:bbbb")
	if got := operatorImageID([]corev1.Pod{a, kueue}); got != "example/controller@sha256:aaaa" {
		t.Fatalf("operator digest beside a Kueue manager: %q", got)
	}
	if got := operatorImageID([]corev1.Pod{kueue}); got != "" {
		t.Fatalf("the Kueue manager alone was read as the operator: %q", got)
	}
	if got := operatorImageID([]corev1.Pod{a, b, kueue}); got != "" {
		t.Fatalf("two operator digests gave %q, want empty", got)
	}
}

// One Pod no Job controls makes the owner chain unresolvable, and flush then holds back every transition after it.
// The run has to end invalid, because the ledger is rebuilt without them.
// Mutation that turns it red: return "" from unattributed.
func TestUnattributedTransitionsInsideTheHorizonInvalidateTheRun(t *testing.T) {
	tr := true
	feed := func(horizon time.Duration, withStray bool) *collector {
		col := newCollector(nil, "ns", "r1", horizon)
		mltj := &platformv1.MLTrainingJob{}
		mltj.Namespace, mltj.Name, mltj.UID = "ns", "a1", "mltj-uid"
		col.submitObserved(queuelab.TrainingTraceRow{Name: "a1"}, "mltj-uid", mltj)
		job := &batchv1.Job{}
		job.Namespace, job.Name, job.UID = "ns", "a1", "job-uid"
		job.OwnerReferences = []metav1.OwnerReference{{Kind: "MLTrainingJob", UID: "mltj-uid", Controller: &tr}}
		col.handle(kindJob, watch.Added, job)
		if withStray {
			stray := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}
			stray.Namespace, stray.Name, stray.UID = "ns", "stray", "stray-uid"
			col.handle(kindPod, watch.Added, stray)
		}
		ready := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
		ready.Namespace, ready.Name, ready.UID = "ns", "a1-pod", "pod-uid"
		ready.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", UID: "job-uid", Controller: &tr}}
		col.handle(kindPod, watch.Modified, ready)
		failed := ready.DeepCopy()
		failed.Status.Phase = corev1.PodFailed
		col.handle(kindPod, watch.Modified, failed)
		return col
	}
	if got := feed(time.Hour, false).unattributed(); got != "" {
		t.Fatalf("a fully attributed run: %q", got)
	}
	col := feed(time.Hour, true)
	reason := col.unattributed()
	if !strings.Contains(reason, "never attributed") || !strings.Contains(reason, kindPod) || !strings.Contains(reason, "-uid") {
		t.Fatalf("pending transitions inside the horizon gave %q", reason)
	}
	col.desync(reason)
	if col.builder.Err() == nil {
		t.Fatal("the builder reports no invalidation")
	}
	// The same transitions seen after the horizon are outside what the run measures.
	if got := feed(0, true).unattributed(); got != "" {
		t.Fatalf("transitions after the horizon invalidated the run: %q", got)
	}
}
