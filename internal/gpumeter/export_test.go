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
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func openLedger(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "m.db"), DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// listAt records one complete list of obs at sec, with every observed pod listed.
func listAt(t *testing.T, s *Store, sec int, obs ...Observation) ApplyResult {
	t.Helper()
	listed := map[string]bool{}
	for _, o := range obs {
		listed[o.UID] = true
	}
	res, err := s.Apply(context.Background(), at(sec), obs, listed)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func spansOf(t *testing.T, s *Store, fromSec, toSec int) []ExportedSpan {
	t.Helper()
	page, err := s.Export(context.Background(), "team-a", at(fromSec), at(toSec))
	if err != nil {
		t.Fatal(err)
	}
	return page.Coverage
}

func span(fromSec, throughSec int) ExportedSpan {
	return ExportedSpan{From: stamp(at(fromSec).UnixNano()), Through: stamp(at(throughSec).UnixNano())}
}

// Mutation that turns this red: extend the latest span whatever the pause, in Store.extendCoverage.
func TestCoverageBreaksWhereTheMeterPausedLongerThanTheGap(t *testing.T) {
	s := openLedger(t)
	if err := s.SetMaxListGap(60 * time.Second); err != nil {
		t.Fatal(err)
	}
	for _, sec := range []int{100, 115, 130, 190} {
		listAt(t, s, sec)
	}
	// 61 s after the last list: one second more than the gap allows.
	listAt(t, s, 251)
	listAt(t, s, 266)

	got := spansOf(t, s, 0, 1000)
	want := []ExportedSpan{span(100, 190), span(251, 266)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("coverage = %v, want %v", got, want)
	}
	// Only spans that meet the window are sent, and a span that ends where the window begins still meets it.
	if got := spansOf(t, s, 190, 250); !reflect.DeepEqual(got, []ExportedSpan{span(100, 190)}) {
		t.Fatalf("coverage of [190, 250) = %v", got)
	}
	if got := spansOf(t, s, 191, 251); len(got) != 0 {
		t.Fatalf("coverage of [191, 251) = %v, want none: no list fell inside it", got)
	}
}

// Mutation that turns this red: call extendCoverage before the early return for a list with a refused row.
func TestAListWithARefusedRowExtendsNoCoverage(t *testing.T) {
	s := openLedger(t)
	listAt(t, s, 100)
	// Zero GPUs breaks a CHECK of the ledger, so the row is refused and the list is not complete.
	res := listAt(t, s, 115, Observation{UID: "u-bad", Namespace: "ns-a", Name: "bad", Attribution: teamA, GPUs: 0, Start: at(110)})
	if len(res.Refused) != 1 {
		t.Fatalf("refused = %v, want one", res.Refused)
	}
	if got := spansOf(t, s, 0, 1000); !reflect.DeepEqual(got, []ExportedSpan{span(100, 100)}) {
		t.Fatalf("coverage = %v, want it to stop at the last complete list", got)
	}
}

func TestAClockThatSteppedBackVouchesForNoNewTime(t *testing.T) {
	s := openLedger(t)
	listAt(t, s, 100)
	listAt(t, s, 130)
	listAt(t, s, 120)
	if got := spansOf(t, s, 0, 1000); !reflect.DeepEqual(got, []ExportedSpan{span(100, 130)}) {
		t.Fatalf("coverage = %v", got)
	}
}

// Mutation that turns this red: drop the recordUnplaced statement from Store.Apply.
func TestATerminalPodThatLostEveryStartIsRecordedAsUnplaced(t *testing.T) {
	s := openLedger(t)
	lost := Observation{UID: "u-lost", Namespace: "ns-a", Name: "lost", Attribution: teamA, GPUs: 2, Terminal: true,
		StartIncomplete: true, Created: at(40)}
	// A terminal pod with no start that never ran loses nothing, and is not recorded.
	never := Observation{UID: "u-never", Namespace: "ns-a", Name: "never", Attribution: teamA, GPUs: 1, Terminal: true, Created: at(41)}
	backwards := Observation{UID: "u-back", Namespace: "ns-a", Name: "back", Attribution: teamA, GPUs: 1, Created: at(42),
		Terminal: true, Unplaceable: UnplacedEndBeforeStart}
	res := listAt(t, s, 100, lost, never, backwards)
	if res.Unplaced != 2 || res.Upserted != 2 {
		t.Fatalf("unplaced %d upserted %d, want 2 and 2", res.Unplaced, res.Upserted)
	}
	// The same pods on the next list are not recorded a second time, and keep their first sighting.
	if again := listAt(t, s, 115, lost, never, backwards); again.Unplaced != 0 {
		t.Fatalf("a second list recorded %d unplaced pods again", again.Unplaced)
	}

	page, err := s.Export(context.Background(), "team-a", at(90), at(200))
	if err != nil {
		t.Fatal(err)
	}
	want := []ExportedUnplaced{
		{UID: "u-back", Namespace: "ns-a", Name: "back", GPUs: 1, Reason: UnplacedEndBeforeStart,
			CreatedAt: stamp(at(42).UnixNano()), FirstSeenAt: stamp(at(100).UnixNano())},
		{UID: "u-lost", Namespace: "ns-a", Name: "lost", GPUs: 2, Reason: UnplacedStartLost,
			CreatedAt: stamp(at(40).UnixNano()), FirstSeenAt: stamp(at(100).UnixNano())},
	}
	if !reflect.DeepEqual(page.Unplaced, want) {
		t.Fatalf("unplaced = %+v, want %+v", page.Unplaced, want)
	}
	// It meets every window from its creation to its first sighting, and none after.
	if p, _ := s.Export(context.Background(), "team-a", at(0), at(41)); len(p.Unplaced) != 1 {
		t.Fatalf("window [0, 41) holds %d unplaced pods, want the one created at 40", len(p.Unplaced))
	}
	if p, _ := s.Export(context.Background(), "team-a", at(101), at(200)); len(p.Unplaced) != 0 {
		t.Fatalf("a window after the first sighting holds %d unplaced pods", len(p.Unplaced))
	}
	if p, _ := s.Export(context.Background(), "team-b", at(0), at(200)); len(p.Unplaced) != 0 {
		t.Fatalf("another tenant was sent %d unplaced pods", len(p.Unplaced))
	}
}

func TestAPodTheLedgerAlreadyTimesIsNotUnplaced(t *testing.T) {
	s := openLedger(t)
	listAt(t, s, 100, Observation{UID: "u-1", Namespace: "ns-a", Name: "p", Attribution: teamA, GPUs: 1, Start: at(90)})
	res := listAt(t, s, 115, Observation{UID: "u-1", Namespace: "ns-a", Name: "p", Attribution: teamA, GPUs: 1, Terminal: true,
		StartIncomplete: true, Created: at(80)})
	if res.Unplaced != 0 || res.Closed != 1 {
		t.Fatalf("unplaced %d closed %d, want 0 and 1", res.Unplaced, res.Closed)
	}
}

// A pod the ledger refused and holds no row for is gone by the next list, which joins the coverage across it.
// Mutation that turns this red: drop refused from the reasons unplaced_pods accepts, so the record is not written.
func TestARefusedPodWithNoRowIsRecordedAsUnplaced(t *testing.T) {
	s := openLedger(t)
	listAt(t, s, 100)
	// A finish before the start breaks a CHECK of the ledger.
	res := listAt(t, s, 115, Observation{UID: "u-bad", Namespace: "ns-a", Name: "bad", Attribution: teamA, GPUs: 1,
		Terminal: true, Start: at(110), End: at(105), Created: at(104)})
	if len(res.Refused) != 1 || res.Unplaced != 1 {
		t.Fatalf("refused %v unplaced %d, want one of each", res.Refused, res.Unplaced)
	}
	listAt(t, s, 130)
	page, err := s.Export(context.Background(), "team-a", at(100), at(130))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(page.Coverage, []ExportedSpan{span(100, 130)}) {
		t.Fatalf("coverage = %v, want the two complete lists joined", page.Coverage)
	}
	if len(page.Unplaced) != 1 || page.Unplaced[0].UID != "u-bad" || page.Unplaced[0].Reason != UnplacedRefused {
		t.Fatalf("unplaced = %+v, want the refused pod", page.Unplaced)
	}
}

// A pod in a back-off can lose every start and be gone before it shows one again.
// Mutations that turn this red: skip such a pod as not started, bound its end by its first sighting, or leave it without an end once it is gone.
func TestAWaitingPodThatLostItsStartRefusesEveryWindowUntilItIsGone(t *testing.T) {
	pod := &corev1.Pod{}
	pod.UID, pod.Name, pod.Namespace = "u-wait", "wait", "ns-a"
	pod.CreationTimestamp.Time = at(40)
	pod.Spec.Containers = []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}, Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}}}}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "c", RestartCount: 1,
		State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}}}
	o, skip := Observe(pod, "nvidia.com/gpu", Attributor{})
	if skip != SkipStartLost || o.Unplaceable != UnplacedStartLost || o.Terminal {
		t.Fatalf("observed %+v (%s), want a pod that is still there and lost its start", o, skip)
	}
	o.Attribution = teamA

	s := openLedger(t)
	listAt(t, s, 100, o)
	listAt(t, s, 115, o)
	unplaced := func(from, to int) int {
		t.Helper()
		p, err := s.Export(context.Background(), "team-a", at(from), at(to))
		if err != nil {
			t.Fatal(err)
		}
		return len(p.Unplaced)
	}
	if got := unplaced(110, 115); got != 1 {
		t.Fatalf("a window after the first sighting of a pod that is still there holds %d, want 1", got)
	}
	// The next list does not show it, and was answered 5 s after it began.
	if _, err := s.ApplyAnswered(context.Background(), at(130), at(135), nil, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	for from, want := range map[int]int{120: 1, 135: 1, 136: 0} {
		if got := unplaced(from, 200); got != want {
			t.Errorf("a window from %d holds %d, want %d", from, got, want)
		}
	}
	// A container that waits for its first run has lost nothing.
	pod.Status.ContainerStatuses[0].RestartCount = 0
	pod.Status.ContainerStatuses[0].LastTerminationState = corev1.ContainerState{}
	if _, skip := Observe(pod, "nvidia.com/gpu", Attributor{}); skip != SkipNotStarted {
		t.Errorf("a pod that never ran was skipped as %q", skip)
	}
}

// A pod recorded while it waited can end with a status that names no container.
// Mutation that turns this red: bound the end only of a pod that this list records as unplaced.
func TestAnUnplacedPodThatEndsWithAnEmptyStatusGetsItsEnd(t *testing.T) {
	s := openLedger(t)
	pod := Observation{UID: "u-1", Namespace: "ns-a", Name: "p", Attribution: teamA, GPUs: 1, Created: at(40),
		StartIncomplete: true, Unplaceable: UnplacedStartLost}
	listAt(t, s, 100, pod)
	pod.StartIncomplete, pod.Unplaceable, pod.Terminal = false, "", true
	listAt(t, s, 115, pod)
	listAt(t, s, 130, pod)
	for from, want := range map[int]int{101: 1, 116: 0} {
		p, err := s.Export(context.Background(), "team-a", at(from), at(200))
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Unplaced) != want {
			t.Errorf("a window from %d holds %d, want %d", from, len(p.Unplaced), want)
		}
	}
}

// A status that is corrected after the pod was recorded as unplaced gives the pod an interval.
// Mutation that turns this red: drop the DELETE FROM unplaced_pods in place.
func TestAnUnplacedPodThatIsLaterTimedIsNoLongerUnplaced(t *testing.T) {
	s := openLedger(t)
	listAt(t, s, 100, Observation{UID: "u-back", Namespace: "ns-a", Name: "back", Attribution: teamA, GPUs: 1, Created: at(42),
		Unplaceable: UnplacedEndBeforeStart})
	listAt(t, s, 115, Observation{UID: "u-back", Namespace: "ns-a", Name: "back", Attribution: teamA, GPUs: 1, Created: at(42),
		Terminal: true, Start: at(50), End: at(60)})
	page, err := s.Export(context.Background(), "team-a", at(0), at(200))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Unplaced) != 0 || len(page.Intervals) != 1 || page.Intervals[0].State != StateObserved {
		t.Fatalf("page = %+v, want one observed interval and no unplaced pod", page)
	}
}

// A start that comes after a lost run says nothing of the time before it.
// Second 120 stands for midnight here, and the known start is at 130.
// Mutations that turn this red: delete the record whatever the observation lost, or bound it by the start itself.
func TestALostRunStaysUnresolvedUpToTheNextKnownStart(t *testing.T) {
	pod := Observation{UID: "u-1", Namespace: "ns-a", Name: "p", Attribution: teamA, GPUs: 1, Created: at(40), StartIncomplete: true}
	waiting, open, ended, unknownEnd := pod, pod, pod, pod
	waiting.Unplaceable = UnplacedStartLost
	open.Start = at(130)
	ended.Start, ended.End, ended.Terminal = at(130), at(140), true
	unknownEnd.Start, unknownEnd.Terminal = at(130), true
	for name, next := range map[string]Observation{"running": open, "ended": ended, "ended without a finish": unknownEnd} {
		t.Run(name, func(t *testing.T) {
			s := openLedger(t)
			unplaced := func(from, to int) int {
				t.Helper()
				p, err := s.Export(context.Background(), "team-a", at(from), at(to))
				if err != nil {
					t.Fatal(err)
				}
				return len(p.Unplaced)
			}
			listAt(t, s, 100, waiting)
			listAt(t, s, 145, next)
			// A later restart shows a later start, which must not stretch the span.
			later := next
			later.Start, later.End, later.Terminal = at(150), at(155), true
			listAt(t, s, 160, later)
			for w, want := range map[[2]int]int{{0, 120}: 1, {120, 200}: 1, {130, 200}: 0} {
				if got := unplaced(w[0], w[1]); got != want {
					t.Errorf("window %v holds %d unplaced pods, want %d", w, got, want)
				}
			}
		})
	}
}

// A row that is still open takes the start that came back, so nothing of the pod is left without a time.
// Mutation that turns this red: bound the record even when every run is on the row.
func TestAStartTheRowTookSettlesThePod(t *testing.T) {
	pod := Observation{UID: "u-1", Namespace: "ns-a", Name: "p", Attribution: teamA, GPUs: 1, Created: at(40), StartIncomplete: true}
	waiting, open := pod, pod
	waiting.Unplaceable = UnplacedStartLost
	open.Start = at(130)
	back := open
	back.Start, back.StartIncomplete = at(50), false
	s := openLedger(t)
	listAt(t, s, 100, waiting)
	listAt(t, s, 145, open)
	listAt(t, s, 160, back)
	p, err := s.Export(context.Background(), "team-a", at(0), at(120))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Unplaced) != 0 || len(p.Intervals) != 1 {
		t.Fatalf("page = %+v, want the interval from the start that came back and no unplaced pod", p)
	}
}

// A row whose end is known keeps its start, so a start that comes back later is on no row and the record must still hold it.
// Second 120 stands for midnight here, and the stored start is at 130.
// Mutations that turn this red: settle the record by the observation's start, or delete it whatever start the row holds.
func TestAStartTheRowDidNotTakeKeepsThePodUnplaced(t *testing.T) {
	pod := Observation{UID: "u-1", Namespace: "ns-a", Name: "p", Attribution: teamA, GPUs: 1, Created: at(40), StartIncomplete: true}
	for name, incomplete := range map[string]bool{"every run is back": false, "a run is still lost": true} {
		t.Run(name, func(t *testing.T) {
			s := openLedger(t)
			waiting, ended := pod, pod
			waiting.Unplaceable = UnplacedStartLost
			ended.Start, ended.End, ended.Terminal = at(130), at(140), true
			listAt(t, s, 100, waiting)
			listAt(t, s, 145, ended)
			corrected := ended
			corrected.Start, corrected.StartIncomplete = at(110), incomplete
			listAt(t, s, 160, corrected)
			for w, want := range map[[2]int]int{{0, 120}: 1, {112, 120}: 1, {130, 200}: 0} {
				p, err := s.Export(context.Background(), "team-a", at(w[0]), at(w[1]))
				if err != nil {
					t.Fatal(err)
				}
				if len(p.Unplaced) != want {
					t.Errorf("window %v holds %d unplaced pods, want %d", w, len(p.Unplaced), want)
				}
			}
		})
	}
}

// A terminal pod first listed with a start and no finish may have held its GPUs until that list.
// Mutation that turns this red: pass false for withUnbounded in Store.Export.
func TestARowWhoseEndNothingBoundsIsExportedForThePeriodItMayReach(t *testing.T) {
	s := openLedger(t)
	listAt(t, s, 100, Observation{UID: "u-noend", Namespace: "ns-a", Name: "noend", Attribution: teamA, GPUs: 1,
		Terminal: true, Start: at(95), Created: at(90)})
	// The period starts after the pod did, within the largest list gap.
	page, err := s.Export(context.Background(), "team-a", at(98), at(400))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Intervals) != 1 || page.Intervals[0].State != StateEndUnknown || page.Intervals[0].LastSeenRunning != nil {
		t.Fatalf("intervals = %+v, want the row whose end nothing bounds", page.Intervals)
	}
	// The list at 100 saw the pod ended, so nothing of it reaches a later period.
	if p, _ := s.Export(context.Background(), "team-a", at(100), at(400)); len(p.Intervals) != 0 {
		t.Fatalf("a period after the list that saw the pod ended was sent %+v", p.Intervals)
	}
	// The report's own selection is unchanged: it counts the row only in the period it started in.
	if ivs, _ := s.Intervals(context.Background(), at(98), at(400), "team-a"); len(ivs) != 0 {
		t.Fatalf("Intervals returned %+v for a period after the start", ivs)
	}
}

// The bound is the list and not the setting: a gap that was lowered since, and a start long before the list, hide nothing.
// Mutation that turns this red: bound the row by its start and maxListGap alone.
func TestAnUnboundedEndReachesToTheListThatSawIt(t *testing.T) {
	s := openLedger(t)
	noend := Observation{UID: "u-late", Namespace: "ns-a", Name: "late", Attribution: teamA, GPUs: 1,
		Terminal: true, Start: at(100), Created: at(90)}
	listAt(t, s, 95)
	listAt(t, s, 150, noend)
	listAt(t, s, 165, noend)
	if err := s.SetMaxListGap(15 * time.Second); err != nil {
		t.Fatal(err)
	}
	for from, want := range map[int]int{149: 1, 150: 0, 160: 0} {
		page, err := s.Export(context.Background(), "team-a", at(from), at(400))
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Intervals) != want {
			t.Errorf("a period from %d was sent %d rows, want %d", from, len(page.Intervals), want)
		}
	}
	// Without that list nothing says when the pod had ended, so every later period is told of it.
	if _, err := s.db.Exec(`DELETE FROM ended_by`); err != nil {
		t.Fatal(err)
	}
	for from, want := range map[int]int{114: 1, 390: 1} {
		if page, _ := s.Export(context.Background(), "team-a", at(from), at(400)); len(page.Intervals) != want {
			t.Errorf("without the list a period from %d was sent %d rows, want %d", from, len(page.Intervals), want)
		}
	}
}

// The meter itself hands a pod whose finish precedes its start to the ledger.
// Mutation that turns this red: drop the append of an unplaceable observation in Meter.Poll.
func TestMeterRecordsAPodWhoseFinishPrecedesItsStart(t *testing.T) {
	p := gpuPod("ns-a", "back", "u-back", 1, 50)
	p = finish(p, 50, 40)
	r := newRig(t, policy("pol-a", "team-a", "ns-a"), p)
	res := r.pollAt(100)
	if res.Skipped[SkipEndBeforeStart] != 1 || res.Unplaced != 1 {
		t.Fatalf("skipped %v unplaced %d", res.Skipped, res.Unplaced)
	}
	page, err := r.store.Export(context.Background(), "team-a", at(0), at(200))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Unplaced) != 1 || page.Unplaced[0].UID != "u-back" || len(page.Intervals) != 0 {
		t.Fatalf("page = %+v", page)
	}
}

// Mutation that turns this red: pass the tenant through to Store.intervals without refusing the empty one.
func TestExportRefusesTheEmptyTenantAndSendsOnlyTheNamedOne(t *testing.T) {
	s := openLedger(t)
	listAt(t, s, 100,
		Observation{UID: "u-a", Namespace: "ns-a", Name: "a", Attribution: teamA, GPUs: 1, Start: at(90)},
		Observation{UID: "u-b", Namespace: "ns-b", Name: "b", Tenant: "team-b", GPUs: 1, Start: at(90)},
		Observation{UID: "u-x", Namespace: "ns-x", Name: "x", Unattributed: ReasonNoPolicy, GPUs: 1, Start: at(90)})
	if _, err := s.Export(context.Background(), "", at(0), at(200)); err == nil {
		t.Fatal("the empty tenant was answered")
	}
	page, err := s.Export(context.Background(), "team-a", at(0), at(200))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Intervals) != 1 || page.Intervals[0].UID != "u-a" {
		t.Fatalf("intervals = %+v, want only team-a's", page.Intervals)
	}
	rr := httptest.NewRecorder()
	ExportHandler(s).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/gpu-meter/intervals?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("no tenant: status %d", rr.Code)
	}
}

func TestExportHandlerRefusesAWindowItCannotRead(t *testing.T) {
	s := openLedger(t)
	for _, q := range []string{
		"tenant=t&from=2026-12-01&to=2026-12-02T00:00:00Z",
		"tenant=t&from=2026-12-02T00:00:00Z",
		"tenant=t&from=2026-12-02T00:00:00Z&to=2026-12-01T00:00:00Z",
		"tenant=t&from=2026-12-02T00:00:00Z&to=2026-12-02T00:00:00Z",
	} {
		rr := httptest.NewRecorder()
		ExportHandler(s).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/gpu-meter/intervals?"+q, nil))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", q, rr.Code)
		}
	}
	rr := httptest.NewRecorder()
	ExportHandler(s).ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/gpu-meter/intervals?tenant=t", nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d", rr.Code)
	}
}

// Mutation that turns this red: return the first MaxExportIntervals rows instead of the error.
func TestExportRefusesMoreIntervalsThanOneAnswerCarries(t *testing.T) {
	s := openLedger(t)
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO gpu_intervals VALUES (?, 'ns-a', 'p', 'team-a', '', 1, 'observed', ?, ?, NULL, 0, 0)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= MaxExportIntervals; i++ {
		if _, err := stmt.ExecContext(ctx, "u-"+strings.Repeat("0", 6-len(itoa(i)))+itoa(i), at(10).UnixNano(), at(20).UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_, err = s.Export(ctx, "team-a", at(0), at(100))
	if !errors.Is(err, ErrTooManyIntervals) {
		t.Fatalf("err = %v, want ErrTooManyIntervals", err)
	}
	rr := httptest.NewRecorder()
	ExportHandler(s).ServeHTTP(rr, httptest.NewRequest(http.MethodGet,
		"/gpu-meter/intervals?tenant=team-a&from="+stamp(at(0).UnixNano())+"&to="+stamp(at(100).UnixNano()), nil))
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422", rr.Code)
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// Mutation that turns this red: call next when the Authorization header is absent.
func TestExportIsServedOnlyToTheToken(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "token")
	if err := os.WriteFile(tok, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := RequireBearerTokenFile(tok, ExportHandler(openLedger(t)))
	if err != nil {
		t.Fatal(err)
	}
	const target = "/gpu-meter/intervals?tenant=t&from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"
	for name, header := range map[string]string{"none": "", "wrong": "Bearer nope", "basic": "Basic s3cret", "bare": "s3cret"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, rr.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("with the token: status %d: %s", rr.Code, rr.Body)
	}

	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", empty, filepath.Join(dir, "absent")} {
		if _, err := RequireBearerTokenFile(path, http.NotFoundHandler()); err == nil {
			t.Errorf("token file %q was accepted", path)
		}
	}
}

// exportGolden is the export's wire format, shared with billing, which reads it with types of its own.
// Billing's GpuMeterContractTest reads the same file, so a field renamed on either side fails a test.
const exportGolden = "testdata/export-page.json"

// The handler's bytes are compared with a file no Go type produced, so a renamed, added or dropped field fails.
// Run with UPDATE_EXPORT_GOLDEN=1 to rewrite the golden after an intended change, which billing must follow.
func TestExportWireFormatMatchesGolden(t *testing.T) {
	s := openLedger(t)
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	sec := func(n int) time.Time { return day.Add(time.Duration(n) * time.Second) }
	ctx := context.Background()
	a := Attribution{Tenant: "team-a"}
	// One row of every state, so every field holds a value that is not its zero and both omissions are pinned.
	first := []Observation{
		{UID: "u-observed", Namespace: "ns-a", Name: "observed", Attribution: a, GPUs: 2, Start: sec(3600).Add(123456789), End: sec(7200), Terminal: true},
		{UID: "u-open", Namespace: "ns-a", Name: "open", Attribution: a, GPUs: 1, Start: sec(100)},
		{UID: "u-gone", Namespace: "ns-a", Name: "gone", Attribution: a, GPUs: 4, Start: sec(200), StartIncomplete: true},
		{UID: "u-noend", Namespace: "ns-a", Name: "noend", Attribution: a, GPUs: 1, Start: sec(300), Terminal: true},
		{UID: "u-lost", Namespace: "ns-a", Name: "lost", Attribution: a, GPUs: 1, Terminal: true, StartIncomplete: true, Created: sec(50)},
	}
	listed := map[string]bool{}
	for _, o := range first {
		listed[o.UID] = true
	}
	if _, err := s.Apply(ctx, sec(7300), first, listed); err != nil {
		t.Fatal(err)
	}
	// The next list no longer shows u-gone, and resolves u-open to another tenant.
	moved := first[1]
	moved.Attribution = Attribution{Tenant: "team-b"}
	if _, err := s.Apply(ctx, sec(7315), []Observation{moved}, map[string]bool{"u-open": true, "u-observed": true, "u-noend": true}); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	ExportHandler(s).ServeHTTP(rr, httptest.NewRequest(http.MethodGet,
		"/gpu-meter/intervals?tenant=team-a&from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var got any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	pretty, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	pretty = append(pretty, '\n')
	if os.Getenv("UPDATE_EXPORT_GOLDEN") == "1" {
		if err := os.WriteFile(exportGolden, pretty, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(exportGolden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pretty, want) {
		t.Fatalf("the export's wire format changed; billing reads this file too.\ngot:\n%s\nwant:\n%s", pretty, want)
	}
}

// A ledger written by the previous layout keeps its rows and gains no coverage, so its past is not vouched for.
// Mutations that turn this red: insert a span from the oldest interval to now in Store.migrateV2, or no bound for the unknown ends.
func TestAVersion2LedgerIsMigratedInPlaceWithNoCoverage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v2.db")
	db, err := sql.Open("sqlite", fileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range schema {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{
		`INSERT INTO schema_migrations VALUES (2, 1)`,
		`INSERT INTO meter_meta VALUES ('kind', 'gpu-second-meter'), ('resource', 'nvidia.com/gpu')`,
		`INSERT INTO gpu_intervals VALUES ('u-old', 'ns-a', 'old', 'team-a', '', 1, 'observed', 1000, 2000, NULL, 0, 0)`,
		`INSERT INTO gpu_intervals VALUES ('u-noend', 'ns-a', 'noend', 'team-b', '', 1, 'end_unknown', 1000, NULL, NULL, 0, 0)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenForRead(path); err == nil {
		t.Fatal("a version 2 file was read without being migrated")
	}

	s, err := Open(path, corev1.ResourceName("nvidia.com/gpu"))
	if err != nil {
		t.Fatal(err)
	}
	page, err := s.Export(context.Background(), "team-a", time.Unix(0, 1), time.Unix(0, 5000))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Intervals) != 1 || len(page.Coverage) != 0 {
		t.Fatalf("page = %+v, want the old row and no coverage", page)
	}
	// An end version 2 did not bound may be as late as the migration and no later.
	for from, want := range map[time.Time]int{time.Unix(0, 1000).Add(24 * time.Hour): 1, time.Now().Add(-time.Minute): 1, time.Now().Add(time.Second): 0} {
		page, err := s.Export(context.Background(), "team-b", from, from.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Intervals) != want {
			t.Errorf("a period from %s was sent %d rows, want %d", from, len(page.Intervals), want)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// The migration was committed: a read-only open now accepts the file.
	ro, err := OpenForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = ro.Close()
}

// answersLate moves the clock past midnight while the pods are being listed.
type answersLate struct {
	client.Reader
	clock *clocktesting.FakePassiveClock
	to    time.Time
}

func (c answersLate) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.PodList); ok {
		c.clock.SetTime(c.to)
	}
	return c.Reader.List(ctx, list, opts...)
}

// A list that starts before midnight and is answered after it may show a pod that ended in between, so the new day is told of it.
// Mutations that turn this red: give ended_by, or recordUnplaced, the start of the list.
func TestAListAnsweredAfterMidnightReachesTheNewDay(t *testing.T) {
	noend := finish(gpuPod("ns-a", "noend", "u-noend", 1, 90), 90, 0)
	noend.Status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.Time{}
	back := finish(gpuPod("ns-a", "back", "u-back", 1, 95), 95, 80)
	r := newRig(t, policy("pol-a", "team-a", "ns-a"), noend, back)
	r.meter.Reader = answersLate{Reader: r.client, clock: r.clock, to: at(103)}
	r.pollAt(99)
	const midnight = 100
	page, err := r.store.Export(context.Background(), "team-a", at(midnight), at(400))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Intervals) != 1 || page.Intervals[0].UID != "u-noend" {
		t.Errorf("intervals of the new day = %+v, want the pod whose end nothing bounds before the answer", page.Intervals)
	}
	if len(page.Unplaced) != 1 || page.Unplaced[0].UID != "u-back" {
		t.Errorf("unplaced pods of the new day = %+v, want the pod whose finish precedes its start", page.Unplaced)
	}
	// Nothing the answer showed happened after it.
	if page, _ = r.store.Export(context.Background(), "team-a", at(104), at(400)); len(page.Intervals)+len(page.Unplaced) != 0 {
		t.Errorf("a period after the answer was sent %+v and %+v", page.Intervals, page.Unplaced)
	}
}
