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

package releasesteps

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

type fakeEvidence struct {
	rows []Evidence
	err  error
	// gateways is the processes the reading names, unread says one of them gave no answer, and witnessed is what the driver last asked with.
	gateways, witnessed []string
	unread              bool
	// takes is called before the rows come back, as the time the reading took.
	takes func()
}

func (f *fakeEvidence) Evidence(_ context.Context, _, _ string, _, witnessed []string) (Reading, error) {
	if f.takes != nil {
		f.takes()
	}
	f.witnessed = witnessed
	return Reading{Rows: f.rows, Gateways: f.gateways, Whole: !f.unread}, f.err
}

type fakeBudget struct{ state BudgetState }

func (f *fakeBudget) BudgetState(context.Context, string, string) BudgetState { return f.state }

// fakeProver answers for each deployment with what the test says its replicas reported.
type fakeProver struct {
	now func() time.Time
	// takes is called before the answer is stamped, as the time the asking took.
	takes     func()
	artifact  map[string]string
	answering map[string]int
	asked     map[string]int
}

func (f *fakeProver) Prove(_ context.Context, d *platformv1.InferenceDeployment) (*Proof, error) {
	f.asked[d.Name]++
	if f.takes != nil {
		f.takes()
	}
	return &Proof{Target: IdentityOf(d), Artifact: f.artifact[d.Name], Answering: f.answering[d.Name], Covered: true, CheckedAt: f.now()}, nil
}

// losingClient fails every update, as a controller does that dies after it decided.
type losingClient struct{ client.Client }

func (losingClient) Update(context.Context, client.Object, ...client.UpdateOption) error {
	return errors.New("killed before the write")
}

// racingClient lets another writer in between this one's read and its update.
type racingClient struct {
	client.Client
	between func()
}

func (c racingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.between != nil {
		c.between()
	}
	return c.Client.Update(ctx, obj, opts...)
}

// It needs a real API server, because the claim is about what one update guarded by a resourceVersion does.
// So it fails without envtest's binaries and does not skip: a skip reads as a pass.
func TestDriverOnAnAPIServer(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		assets = filepath.Join("..", "..", "bin", "k8s", "1.36.2-linux-amd64")
	}
	if _, err := os.Stat(filepath.Join(assets, "kube-apiserver")); err != nil {
		t.Fatalf("no envtest binaries at %s (set KUBEBUILDER_ASSETS or run make setup-envtest): %v", assets, err)
	}
	env := &envtest.Environment{BinaryAssetsDirectory: assets,
		CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	defer func() { _ = env.Stop() }()
	scheme := runtime.NewScheme()
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	deployment := func(name, uri string) *platformv1.InferenceDeployment {
		d := &platformv1.InferenceDeployment{Spec: platformv1.InferenceDeploymentSpec{Model: platformv1.InferenceModel{Name: "m", StorageURI: uri},
			Image: "registry.example/engine:1", GPUCount: 1, Replicas: 2}}
		d.Namespace, d.Name = "default", name
		return d
	}
	for _, d := range []*platformv1.InferenceDeployment{deployment("m", "s3://models/m/1"), deployment("m-canary", "s3://models/m/2")} {
		if err := cl.Create(ctx, d); err != nil {
			t.Fatalf("create %s: %v", d.Name, err)
		}
	}
	key := types.NamespacedName{Namespace: "default", Name: "m-canary"}
	now := t0
	clock := func() time.Time { return now }
	ev, budget := &fakeEvidence{}, &fakeBudget{state: BudgetOK}
	prover := &fakeProver{now: clock, artifact: map[string]string{"m": "rev-old", "m-canary": "rev-new"},
		answering: map[string]int{"m": 2, "m-canary": 2}, asked: map[string]int{}}
	// Every call builds a driver of its own, which is all a restart is: nothing is kept between two decisions.
	driver := func(c client.Client) *Driver {
		return &Driver{Client: c, Evidence: ev, Budget: budget, Prover: prover, Now: clock}
	}
	read := func() (*platformv1.InferenceDeployment, State) {
		t.Helper()
		var d platformv1.InferenceDeployment
		if err := cl.Get(ctx, key, &d); err != nil {
			t.Fatal(err)
		}
		s, _, err := ReadState(&d)
		if err != nil {
			t.Fatal(err)
		}
		return &d, s
	}
	step := func(want Action) Decision {
		t.Helper()
		d, err := driver(cl).Step(ctx, key)
		if err != nil || d.Action != want {
			t.Fatalf("Step = %s (%s), %v; want %s", d.Action, d.Reason, err, want)
		}
		return d
	}
	plan := Plan{Steps: []Step{{10, time.Minute}, {100, 2 * time.Minute}}, MinSamples: 20, MaxErrorPermille: 50,
		Grace: 30 * time.Second, ProofMaxAge: time.Minute}

	// A candidate whose replicas answer with something else is not released.
	prover.artifact["m-canary"] = "rev-old"
	if _, err := driver(cl).Begin(ctx, key, "m", "r1", plan, "rev-new", "rev-old"); err == nil {
		t.Fatal("Begin accepted a candidate that still answers with the old artifact")
	}
	if d, _ := read(); d.Annotations[WeightAnnotation] != "" || d.Annotations[RecordAnnotation] != "" {
		t.Fatalf("a refused Begin wrote %v", d.Annotations)
	}
	prover.artifact["m-canary"] = "rev-new"
	// Nor is one whose old revision does not answer with what a rollback would have to return to.
	prover.artifact["m"] = "rev-older"
	if _, err := driver(cl).Begin(ctx, key, "m", "r1", plan, "rev-new", "rev-old"); err == nil {
		t.Fatal("Begin accepted an old revision that answers with another artifact")
	}
	prover.artifact["m"] = "rev-old"
	// Nor is one whose first cohort could not be judged, because a gateway replica gave no answer.
	ev.gateways, ev.unread = []string{"gw-b@2", "gw-a@1"}, true
	if _, err := driver(cl).Begin(ctx, key, "m", "r1", plan, "rev-new", "rev-old"); err == nil {
		t.Fatal("Begin started a release with a gateway replica unread")
	}
	ev.unread, ev.err = false, errors.New("the gateway namespace cannot be listed")
	if _, err := driver(cl).Begin(ctx, key, "m", "r1", plan, "rev-new", "rev-old"); err == nil {
		t.Fatal("Begin started a release with no reading of the gateways")
	}
	ev.err = nil
	begun, err := driver(cl).Begin(ctx, key, "m", "r1", plan, "rev-new", "rev-old")
	if err != nil {
		t.Fatal(err)
	}
	obj, s := read()
	if !slices.Equal(s.Gateways, []string{"gw-a@1", "gw-b@2"}) {
		t.Fatalf("the first cohort was opened before %v", s.Gateways)
	}
	uid, digest := string(obj.UID), ArtifactDigest(&obj.Spec)
	if got, want := obj.Annotations[WeightAnnotation], "10/"+digest+"/r1.1"; got != want || s.Seq != 1 || s.StableReplicas != 2 || begun.Release != "r1" {
		t.Fatalf("after Begin the weight is %q, want %q; record %+v", got, want, s)
	}
	if _, err := driver(cl).Begin(ctx, key, "m", "r2", plan, "rev-new", "rev-old"); err == nil {
		t.Fatal("a second Begin replaced a release that was running")
	}
	// The candidate of this release cannot be the old revision of the next while it still carries its weight.
	if _, err := driver(cl).Begin(ctx, types.NamespacedName{Namespace: "default", Name: "m"}, "m-canary", "r3", plan, "rev-old", "rev-new"); err == nil {
		t.Fatal("Begin accepted an old revision that still carries a weight")
	}
	good := func(epoch string) Evidence {
		return Evidence{Epoch: epoch, Backend: uid, Started: 100, OK: 100, Left: true, CoveredSince: t0.Add(-time.Hour)}
	}

	// The cohort is held to the processes on its record, whatever the reading names now.
	step(ActionWait)
	if !slices.Equal(ev.witnessed, []string{"gw-a@1", "gw-b@2"}) {
		t.Fatalf("the reading was asked with %v as the cohort's processes", ev.witnessed)
	}
	// A restart in the middle of a step neither loses the step nor ends it early.
	now = t0.Add(59 * time.Second)
	ev.rows = []Evidence{good("r1.1")}
	askedBefore := prover.asked["m"]
	step(ActionWait)
	// Asking costs a request to every replica, so nobody is asked while no rollback is owed.
	if prover.asked["m"] != askedBefore {
		t.Fatal("the old revision's replicas were asked with no rollback owed")
	}
	if again, _ := read(); again.ResourceVersion != obj.ResourceVersion {
		t.Fatal("a wait wrote to the object")
	}

	// The controller dies between its decision and its write, and then a late observation of an earlier release arrives.
	now = t0.Add(time.Minute)
	if d, err := driver(losingClient{cl}).Step(ctx, key); err == nil || d.Action != ActionWait {
		t.Fatalf("a failed write reported %s, %v", d.Action, err)
	}
	if again, _ := read(); again.ResourceVersion != obj.ResourceVersion {
		t.Fatal("the lost decision reached the object")
	}
	ev.rows = []Evidence{{Epoch: "r0.1", Backend: uid, Started: 100, Failed: 100}, good("r1.1")}
	// The reading takes five seconds, and the next phase begins when it is written and not when the reading began.
	ev.takes = func() { now = now.Add(5 * time.Second) }
	step(ActionCloseEpoch)
	ev.takes = nil
	obj, s = read()
	if !s.Since.Equal(t0.Add(65 * time.Second)) {
		t.Fatalf("the phase is stamped %s, want the time after the slow reading", s.Since.Sub(t0))
	}
	if obj.Annotations[WeightAnnotation] != "10/"+digest+"/r1.2" || s.Phase != PhaseSettling || s.Judged != 1 || len(s.Verdicts) != 0 {
		t.Fatalf("after the close: weight %q, record %+v", obj.Annotations[WeightAnnotation], s)
	}

	// A reader that could not reach every gateway says so, and the rows it did get are not a pass.
	now = t0.Add(75 * time.Second)
	ev.err = errors.New("one gateway did not answer")
	step(ActionWait)
	ev.err = nil

	// The cohort passed, and a replica of the candidate now answers with something nobody judged: the weight stays.
	prover.artifact["m-canary"] = "rev-other"
	candidateAsked := prover.asked["m-canary"]
	if d := step(ActionHold); d.Reason != ReasonCandidateUnproven || d.Verdict != VerdictPass {
		t.Fatalf("an unproven candidate = %s (%s)", d.Action, d.Reason)
	}
	if obj, s = read(); obj.Annotations[WeightAnnotation] != "10/"+digest+"/r1.2" || s.Phase != PhaseHeld || prover.asked["m-canary"] != candidateAsked+1 {
		t.Fatalf("held: weight %q, record %+v, asked %d times", obj.Annotations[WeightAnnotation], s, prover.asked["m-canary"]-candidateAsked)
	}
	step(ActionWait)
	prover.artifact["m-canary"] = "rev-new"

	// Two controllers decide on the same record: one update is taken and the other is refused.
	var inner Decision
	racer := racingClient{Client: cl, between: func() { inner = step(ActionAdvance) }}
	if _, err := driver(racer).Step(ctx, key); !apierrors.IsConflict(err) {
		t.Fatalf("the writer that lost the race got %v, want a conflict", err)
	}
	obj, s = read()
	if s.Seq != 3 || s.Step != 1 || len(s.Verdicts) != 1 || inner.Next.Seq != 3 || obj.Annotations[WeightAnnotation] != "100/"+digest+"/r1.3" {
		t.Fatalf("after the race: weight %q, record %+v", obj.Annotations[WeightAnnotation], s)
	}

	// Somebody else writes the weight: nothing is decided on top of it.
	foreign := obj.DeepCopy()
	foreign.Annotations[WeightAnnotation] = "100/" + digest + "/mine.1"
	if err := cl.Update(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	ev.rows = []Evidence{{Epoch: "r1.3", Backend: uid, Started: 100, OK: 50, Failed: 50}}
	if d, err := driver(cl).Step(ctx, key); !errors.Is(err, ErrForeignWeight) || d.Action != ActionWait {
		t.Fatalf("Step on a foreign weight = %s, %v", d.Action, err)
	}
	obj, _ = read()
	obj.Annotations[WeightAnnotation] = "100/" + digest + "/r1.3"
	if err := cl.Update(ctx, obj); err != nil {
		t.Fatal(err)
	}

	// The candidate fails after 100 percent while the old revision answers from one replica of the two it had.
	// Its object is as Ready as before, and that is not asked.
	prover.answering["m"] = 1
	asked := prover.asked["m"]
	d := step(ActionFreeze)
	obj, s = read()
	if d.Verdict != VerdictFail || s.Phase != PhaseFrozen || !s.RollbackDue || obj.Annotations[WeightAnnotation] != "100/"+digest+"/r1.3" || prover.asked["m"] != asked+1 {
		t.Fatalf("with the old revision unproven: %s, weight %q, record %+v", d.Action, obj.Annotations[WeightAnnotation], s)
	}
	step(ActionWait)
	// It answers from both again: the one rollback happens, and the record says how many requests the failure touched.
	// Asking takes two seconds, so the proof is stamped after the driver first read the clock.
	prover.answering["m"] = 2
	now = now.Add(10 * time.Second)
	prover.takes = func() { now = now.Add(2 * time.Second) }
	step(ActionRollBack)
	obj, s = read()
	if obj.Annotations[WeightAnnotation] != "0/"+digest+"/r1.4" || s.Phase != PhaseRolledBack || s.Affected() != 50 {
		t.Fatalf("after the rollback: weight %q, affected %d, record %+v", obj.Annotations[WeightAnnotation], s.Affected(), s)
	}
	step(ActionWait)
}
