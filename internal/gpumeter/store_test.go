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
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// failingPolicyReader refuses the policy list and passes every other list through.
type failingPolicyReader struct{ client.Reader }

func (f failingPolicyReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*platformv1.GPUQuotaPolicyList); ok {
		return errors.New("gpuquotapolicies is forbidden")
	}
	return f.Reader.List(ctx, list, opts...)
}

func TestStoreRoundTripsEveryStateThroughAReadOnlyOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	s, err := Open(path, DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	obs := []Observation{
		{UID: "u-obs", Namespace: "ns-a", Name: "a", Attribution: teamA, GPUs: 2, Start: at(10), End: at(70), Terminal: true,
			StartIncomplete: true},
		{UID: "u-open", Namespace: "ns-a", Name: "b", Attribution: teamA, GPUs: 1, Start: at(20)},
		{UID: "u-gone", Namespace: "ns-x", Name: "c", Unattributed: ReasonNoPolicy, GPUs: 4, Start: at(5)},
	}
	if _, err := s.Apply(ctx, at(80), obs, map[string]bool{"u-obs": true, "u-open": true, "u-gone": true}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Apply(ctx, at(95), nil, map[string]bool{"u-obs": true, "u-open": true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Gone != 1 {
		t.Fatalf("gone = %d, want 1", res.Gone)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := OpenForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got, err := r.Intervals(ctx, at(0), at(1000), "")
	if err != nil {
		t.Fatal(err)
	}
	want := []Interval{
		{UID: "u-gone", Namespace: "ns-x", Name: "c", Unattributed: ReasonNoPolicy, GPUs: 4,
			State: StateUnobservedEnd, Start: at(5), LastSeenRunning: at(80)},
		{UID: "u-obs", Namespace: "ns-a", Name: "a", Attribution: teamA, GPUs: 2, State: StateObserved,
			Start: at(10), End: at(70), StartIncomplete: true},
		{UID: "u-open", Namespace: "ns-a", Name: "b", Attribution: teamA, GPUs: 1, State: StateOpen,
			Start: at(20), LastSeenRunning: at(80)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read back\n%+v\nwant\n%+v", got, want)
	}

	// A read-only open cannot write.
	if _, err := r.Apply(ctx, at(100), obs[:1], nil); err == nil {
		t.Fatal("a read-only ledger accepted a write")
	}
}

func TestOpenForReadRefusesAMissingLedgerAndAnotherSchema(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "never.db")
	if _, err := OpenForRead(absent); err == nil || !strings.Contains(err.Error(), "unread ledger") {
		t.Fatalf("OpenForRead(absent) = %v, want the unread-ledger refusal", err)
	}

	path := filepath.Join(t.TempDir(), "m.db")
	s, err := Open(path, DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO schema_migrations VALUES (99, 1)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := OpenForRead(path); err == nil || !strings.Contains(err.Error(), "schema version 99") {
		t.Fatalf("OpenForRead(v99) = %v, want a version refusal", err)
	}
	if _, err := Open(path, DefaultResource); err == nil || !strings.Contains(err.Error(), "schema version 99") {
		t.Fatalf("Open(v99) = %v, want a version refusal", err)
	}
}

// The schema refuses a row that contradicts itself, so a bug upstream of the store cannot be summed later.
func TestSchemaRefusesSelfContradictoryRows(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "m.db"), DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ins := `INSERT INTO gpu_intervals VALUES (?, 'ns', 'n', ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	// The control row is accepted, so each refusal below is the one rule its row breaks.
	if _, err := s.db.Exec(ins, "ok", "t", "", 1, "open", 1, nil, 1, 0, 0); err != nil {
		t.Fatalf("the control row was refused: %v", err)
	}
	for name, args := range map[string][]any{
		"zero gpus":                {"u1", "t", "", 0, "open", 1, nil, 1, 0, 0},
		"open with an end":         {"u2", "t", "", 1, "open", 1, 2, 1, 0, 0},
		"observed without end":     {"u3", "t", "", 1, "observed", 1, nil, 1, 0, 0},
		"end before start":         {"u4", "t", "", 1, "observed", 5, 4, 1, 0, 0},
		"tenant and a reason":      {"u5", "t", "no_policy", 1, "open", 1, nil, 1, 0, 0},
		"no tenant and a reason":   {"u6", "", "", 1, "open", 1, nil, 1, 0, 0},
		"unknown reason":           {"u7", "", "guess", 1, "open", 1, nil, 1, 0, 0},
		"unknown state":            {"u8", "t", "", 1, "closed", 1, nil, 1, 0, 0},
		"open never seen running":  {"u9", "t", "", 1, "open", 1, nil, nil, 0, 0},
		"end_unknown with an end":  {"u10", "t", "", 1, "end_unknown", 1, 2, nil, 0, 0},
		"flag outside 0 and 1":     {"u11", "t", "", 1, "open", 1, nil, 1, 2, 0},
		"policy flag outside 0, 1": {"u12", "t", "", 1, "open", 1, nil, 1, 0, 2},
	} {
		if _, err := s.db.Exec(ins, args...); err == nil {
			t.Errorf("%s: the schema accepted it", name)
		}
	}
}

// A listed pod that produced no observation is still present, so its open interval must not be closed as gone.
func TestAListedPodWithoutAnObservationKeepsItsRow(t *testing.T) {
	p := gpuPod("ns-a", "p", "uid-1", 1, 10)
	r := newRig(t, policy("pa", "team-a", "ns-a"), p)
	r.pollAt(20)
	q := p.DeepCopy()
	q.Status.ContainerStatuses[0].State = terminated(10, 5)
	q.Status.Phase = corev1.PodFailed
	r.update(q)
	if res := r.pollAt(30); res.Gone != 0 || res.Skipped[SkipEndBeforeStart] != 1 {
		t.Fatalf("poll = %+v, want nothing gone and one skipped as %s", res, SkipEndBeforeStart)
	}
	if ivs := r.intervals(); len(ivs) != 1 || ivs[0].State != StateOpen {
		t.Fatalf("ledger rows = %+v, want the row still open", ivs)
	}
}

// A pod that has not started a container holds no time the design counts, and its later start is what is recorded.
func TestAPodNotYetStartedIsNotRecordedUntilItStarts(t *testing.T) {
	p := gpuPod("ns-a", "p", "uid-1", 1, 0)
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: corev1.ContainerState{
		Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}}
	r := newRig(t, policy("pa", "team-a", "ns-a"), p)
	if res := r.pollAt(5); res.Skipped[SkipNotStarted] != 1 || len(r.intervals()) != 0 {
		t.Fatalf("poll = %+v with %d rows, want the pod skipped as not started", res, len(r.intervals()))
	}
}

// A failed policy list records nothing, because every pod would otherwise be written as unattributed.
func TestAFailedPolicyListRecordsNothing(t *testing.T) {
	r := newRig(t, gpuPod("ns-a", "p", "uid-1", 1, 0))
	r.meter.Reader = failingPolicyReader{r.client}
	if _, err := r.meter.Poll(context.Background()); err == nil {
		t.Fatal("poll succeeded without the policies")
	}
	if n := len(r.intervals()); n != 0 {
		t.Fatalf("ledger rows = %d, want 0", n)
	}
}

func TestSummarizeRefusesOverflowAndAnEmptyPeriod(t *testing.T) {
	huge := []Interval{
		{UID: "a", Attribution: teamA, GPUs: math.MaxInt64 / int64(time.Hour), State: StateObserved, Start: at(0), End: at(3600)},
		{UID: "b", Attribution: teamA, GPUs: math.MaxInt64 / int64(time.Hour), State: StateObserved, Start: at(0), End: at(3600)},
	}
	if _, err := Summarize(huge, at(0), at(3600), at(3600)); !errors.Is(err, ErrOverflow) {
		t.Fatalf("Summarize(huge) = %v, want ErrOverflow", err)
	}
	if _, err := Summarize(nil, at(10), at(10), at(10)); err == nil {
		t.Fatal("an empty period was accepted")
	}
}

func TestGPUNanosPrintsWithoutRounding(t *testing.T) {
	for n, want := range map[GPUNanos]string{0: "0", gs(90): "90", GPUNanos(1_500_000_000): "1.5", GPUNanos(1): "0.000000001"} {
		if got := n.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", int64(n), got, want)
		}
	}
}
