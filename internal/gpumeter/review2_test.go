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
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// These pin the fixes from the second review, before any run.

// unknownStatus is how the kubelet reports a container whose state it lost: terminated, with no timestamps.
func unknownStatus() corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "ContainerStatusUnknown", ExitCode: 137}}
}

func TestATerminalStatusWithoutStartsClosesAHeldRowAndCreatesNone(t *testing.T) {
	held := gpuPod("ns-a", "held", "uid-held", 1, 10)
	never := gpuPod("ns-a", "never", "uid-never", 1, 0)
	never.Status.Phase = corev1.PodFailed
	never.Status.ContainerStatuses[0].State = unknownStatus()
	r := newRig(t, policy("pa", "team-a", "ns-a"), held, never)
	r.pollAt(20)

	q := held.DeepCopy()
	q.Status.Phase = corev1.PodFailed
	q.Status.ContainerStatuses[0].State = unknownStatus()
	r.update(q)
	if res := r.pollAt(30); res.Closed != 1 {
		t.Fatalf("poll = %+v, want one held row closed", res)
	}

	ivs := r.intervals()
	if len(ivs) != 1 || ivs[0].UID != "uid-held" || ivs[0].State != StateEndUnknown {
		t.Fatalf("ledger rows = %+v, want only the held pod, as end_unknown", ivs)
	}
	r.clock.SetTime(at(10_000))
	u := usageOf(t, r.usage(0, 20_000), teamA)
	if u.Provisional != 0 || u.EstimateListTime != gs(10) || u.EndUnknown != 1 {
		t.Fatalf("usage = %+v, want no provisional time and an estimate of 10 to the last running sighting", u)
	}
}

func TestOnlyRunsWithAStartTimeCountAsShown(t *testing.T) {
	noStart := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: mt(40)}}
	waiting := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	for name, tc := range map[string]struct {
		cs   corev1.ContainerStatus
		lost bool
	}{
		"back-off after the second run": {corev1.ContainerStatus{RestartCount: 1, State: waiting,
			LastTerminationState: terminated(30, 40)}, true},
		"previous run without a start": {corev1.ContainerStatus{RestartCount: 1, State: terminated(50, 60),
			LastTerminationState: noStart}, true},
		"both runs shown":              {corev1.ContainerStatus{RestartCount: 1, State: terminated(50, 60), LastTerminationState: terminated(30, 40)}, false},
		"first run":                    {corev1.ContainerStatus{State: running("c", 10).State}, false},
		"never run, still creating":    {corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}, false},
		"back-off after the first run": {corev1.ContainerStatus{State: waiting, LastTerminationState: terminated(30, 40)}, false},
	} {
		if got := runsLost(&tc.cs); got != tc.lost {
			t.Errorf("%s: runsLost = %t, want %t", name, got, tc.lost)
		}
	}

	// Through the ledger: a first sighting in back-off after the second run keeps the later finish out of EXACT.
	p := gpuPod("ns-a", "p", "uid-1", 1, 0)
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1, State: waiting,
		LastTerminationState: terminated(30, 40)}}
	r := newRig(t, policy("pa", "team-a", "ns-a"), p)
	r.pollAt(45)
	q := p.DeepCopy()
	q.Status.Phase = corev1.PodSucceeded
	q.Status.ContainerStatuses[0] = corev1.ContainerStatus{Name: "main", RestartCount: 2,
		LastTerminationState: terminated(30, 40), State: terminated(50, 60)}
	r.update(q)
	r.pollAt(70)
	if u := usageOf(t, r.usage(0, 100), teamA); u.Exact != 0 || u.StartIncompleteCount != 1 {
		t.Fatalf("usage = %+v, want nothing exact and one start-incomplete interval", u)
	}
}

func TestAPolicyChangeIsRecordedOnRepeatedTerminalSightings(t *testing.T) {
	done := finish(gpuPod("ns-a", "done", "uid-done", 2, 0), 10, 40)
	lost := gpuPod("ns-a", "lost", "uid-lost", 1, 10)
	lost.Status.Phase = corev1.PodFailed
	lost.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{StartedAt: mt(10)}}
	pa := policy("pa", "team-a", "ns-a")
	r := newRig(t, pa, done, lost)
	r.pollAt(50)
	before := usageOf(t, r.usage(0, 100), teamA)

	if err := r.client.Delete(context.Background(), pa); err != nil {
		t.Fatal(err)
	}
	if err := r.client.Create(context.Background(), policy("pb", "team-b", "ns-a")); err != nil {
		t.Fatal(err)
	}
	r.pollAt(60)
	us := r.usage(0, 100)
	if len(us) != 1 {
		t.Fatalf("usage = %+v, want team-a alone", us)
	}
	after := usageOf(t, us, teamA)
	if after.PolicyChanged != 2 {
		t.Fatalf("policy changed = %d, want 2: the observed and the end_unknown row were both seen again", after.PolicyChanged)
	}
	after.PolicyChanged = 0
	if after != before {
		t.Fatalf("after %+v, before %+v; the flag must change nothing else", after, before)
	}
}

// sqlitecache is a foreign name that a LIKE 'sqlite_%' filter would have taken for one of SQLite's own.
func TestAForeignDatabaseIsRefusedAndLeftUntouched(t *testing.T) {
	for _, table := range []string{"accounts", "sqlitecache"} {
		t.Run(table, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "other.db")
			db, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`CREATE TABLE ` + table + ` (id INTEGER PRIMARY KEY)`); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(path, DefaultResource); err == nil || !strings.Contains(err.Error(), "not a gpu meter ledger") {
				t.Fatalf("Open(foreign) = %v, want a refusal", err)
			}
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			_ = db.Close()
			if n != 1 {
				t.Fatalf("the foreign database holds %d objects after the refusal, want its own 1", n)
			}
		})
	}
}

// A ledger of the earlier version-1 layout is refused by its version.
func TestAVersionOneLedgerIsRefusedByVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	s, err := Open(path, DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DELETE FROM schema_migrations`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO schema_migrations VALUES (1, 1)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	for name, open := range map[string]func() error{
		"Open":        func() error { _, err := Open(path, DefaultResource); return err },
		"OpenForRead": func() error { _, err := OpenForRead(path); return err },
	} {
		if err := open(); err == nil || !strings.Contains(err.Error(), "schema version 1") {
			t.Errorf("%s(v1) = %v, want a refusal naming version 1", name, err)
		}
	}
}

func TestValidateResourceChecksTheQuotaForm(t *testing.T) {
	label := strings.Repeat("a", 61)
	// 4 x 61 + 3 dots + ".com" is 251 characters: a valid prefix alone, too long once quota prepends requests.
	long := corev1.ResourceName(strings.Join([]string{label, label, label, label}, ".") + ".com/gpu")
	if err := ValidateResource(long); err == nil || !strings.Contains(err.Error(), "quota form") {
		t.Fatalf("ValidateResource(%d-character prefix) = %v, want the quota-form refusal", len(long)-4, err)
	}
}
