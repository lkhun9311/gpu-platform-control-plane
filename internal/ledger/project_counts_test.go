package ledger

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// status.phase has no default, so a run the controller has not reconciled yet carries the empty phase.
// The table refuses that phase, and one such run must not roll back the finished runs projected beside it.
// Mutation that turns it red: write a run with an empty phase like any other.
func TestAnUnreconciledRunDoesNotStopTheProjection(t *testing.T) {
	s := openTemp(t)
	start := time.Unix(1_699_999_000, 0)
	done := runWith("uid-done", "done", platformv1.WorkloadRunComplete, &start, start.Add(time.Minute), obs(0, "Ready", true))
	fresh := platformv1.WorkloadRun{
		UID: types.UID("uid-new"), Name: "just-created", Namespace: "default",
		Spec: platformv1.WorkloadRunSpec{
			Scenario: platformv1.ScenarioServingPodKilled,
			Target:   platformv1.WorkloadRunTarget{Kind: "InferenceDeployment", Name: "served", Namespace: "default"},
		},
	}
	p, err := s.ProjectWorkloadRuns([]platformv1.WorkloadRun{done, fresh}, projectedAt)
	if err != nil {
		t.Fatalf("a run with an empty phase beside a Complete run: %v", err)
	}
	if runs, _ := counts(t, s); runs != 1 {
		t.Errorf("%d rows stored, want the Complete run alone", runs)
	}
	if p.RunsSeen != 2 || p.RunsWritten != 1 || p.RunsNotStarted != 1 {
		t.Errorf("projection %+v, want 2 seen, 1 written and 1 not started", p)
	}
}

// A run with no phase and a trail is not an unreconciled one, and skipping it would drop evidence in silence.
// Mutation that turns it red: skip every run with an empty phase.
func TestAPhaselessRunWithObservationsIsRefused(t *testing.T) {
	s := openTemp(t)
	start := time.Unix(1_699_999_000, 0)
	odd := runWith("uid-odd", "odd", "", &start, start.Add(time.Minute), obs(0, "Ready", true))
	if _, err := s.ProjectWorkloadRuns([]platformv1.WorkloadRun{odd}, projectedAt); err == nil || !strings.Contains(err.Error(), "no phase") {
		t.Fatalf("a run with observations and no phase: %v, want a refusal naming the missing phase", err)
	}
}

// A run without lastObservedAt may create its row and never replace it, so its replay stores nothing.
// The written count is what an operator reads to decide the ledger is current, so it must say so.
// Mutation that turns it red: raise RunsWritten after the UPSERT whatever it changed.
func TestAReplayThatChangesNoRowIsNotCountedAsWritten(t *testing.T) {
	s := openTemp(t)
	refused := platformv1.WorkloadRun{
		UID: types.UID("uid-refused"), Name: "refused", Namespace: "default",
		Spec: platformv1.WorkloadRunSpec{
			Scenario: platformv1.ScenarioServingPodKilled,
			Target:   platformv1.WorkloadRunTarget{Kind: "InferenceDeployment", Name: "gone", Namespace: "default"},
		},
		Status: platformv1.WorkloadRunStatus{Phase: platformv1.WorkloadRunRefused, Reason: "target does not exist"},
	}
	first, err := s.ProjectWorkloadRuns([]platformv1.WorkloadRun{refused}, projectedAt)
	if err != nil || first.RunsWritten != 1 || first.RunsUnchanged != 0 {
		t.Fatalf("first projection %+v: %v", first, err)
	}
	later := projectedAt.Add(time.Hour)
	p, err := s.ProjectWorkloadRuns([]platformv1.WorkloadRun{refused}, later)
	if err != nil {
		t.Fatalf("second projection: %v", err)
	}
	var stored int64
	if err := s.db.QueryRow(`SELECT projected_at_unix_nanos FROM workload_runs WHERE uid='uid-refused'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != projectedAt.UnixNano() {
		t.Fatalf("the replay rewrote the row: projected at %d", stored)
	}
	if p.RunsWritten != 0 || p.RunsUnchanged != 1 {
		t.Errorf("replay %+v, want 0 written and 1 unchanged", p)
	}
}
