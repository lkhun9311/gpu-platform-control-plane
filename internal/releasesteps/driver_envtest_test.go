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
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	// models is the model each reading was asked for.
	models []string
	// takes is called before the rows come back, as the time the reading took.
	takes func()
}

func (f *fakeEvidence) Evidence(_ context.Context, _, model, _ string, _, witnessed []string) (Reading, error) {
	f.models = append(f.models, model)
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

// apiServer starts a real API server with the CRDs.
// It fails without envtest's binaries and does not skip: a skip reads as a pass.
func apiServer(t *testing.T) (context.Context, client.Client) {
	t.Helper()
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
	t.Cleanup(func() { _ = env.Stop() })
	scheme := runtime.NewScheme()
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx, cl
}

// deployment is a deployment of the model in the default namespace that its owner handed to the release API.
func deployment(model, name, uri string) *platformv1.InferenceDeployment {
	d := &platformv1.InferenceDeployment{Spec: platformv1.InferenceDeploymentSpec{Model: platformv1.InferenceModel{Name: model, StorageURI: uri},
		Image: "registry.example/engine:1", GPUCount: 1, Replicas: 2}}
	d.Namespace, d.Name, d.Labels = "default", name, map[string]string{OwnerLabel: OwnerValue}
	return d
}

// It needs a real API server, because the claim is about what one update guarded by a resourceVersion does.
func TestDriverOnAnAPIServer(t *testing.T) {
	ctx, cl := apiServer(t)
	for _, d := range []*platformv1.InferenceDeployment{deployment("m", "m", "s3://models/m/1"), deployment("m", "m-canary", "s3://models/m/2")} {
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
	if got, want := obj.Annotations[WeightAnnotation], "10/"+digest+"/"+cohort(uid, "r1.1"); got != want || s.Seq != 1 || s.StableReplicas != 2 || begun.Release != "r1" {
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
	ev.rows = []Evidence{good(cohort(uid, "r1.1"))}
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
	ev.rows = []Evidence{{Epoch: cohort(uid, "r0.1"), Backend: uid, Started: 100, Failed: 100}, good(cohort(uid, "r1.1")), good(cohort(uid, "r1.2"))}
	// The reading takes five seconds, and the next phase begins when it is written and not when the reading began.
	ev.takes = func() { now = now.Add(5 * time.Second) }
	step(ActionCloseEpoch)
	ev.takes = nil
	obj, s = read()
	if !s.Since.Equal(t0.Add(65 * time.Second)) {
		t.Fatalf("the phase is stamped %s, want the time after the slow reading", s.Since.Sub(t0))
	}
	if obj.Annotations[WeightAnnotation] != "10/"+digest+"/"+cohort(string(obj.UID), "r1.2") || s.Phase != PhaseSettling || s.Judged != 1 || len(s.Verdicts) != 0 {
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
	if obj, s = read(); obj.Annotations[WeightAnnotation] != "10/"+digest+"/"+cohort(string(obj.UID), "r1.2") || s.Phase != PhaseHeld || prover.asked["m-canary"] != candidateAsked+1 {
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
	if s.Seq != 3 || s.Step != 1 || len(s.Verdicts) != 1 || inner.Next.Seq != 3 || obj.Annotations[WeightAnnotation] != "100/"+digest+"/"+cohort(string(obj.UID), "r1.3") {
		t.Fatalf("after the race: weight %q, record %+v", obj.Annotations[WeightAnnotation], s)
	}

	// Somebody else writes the weight: nothing is decided on top of it.
	foreign := obj.DeepCopy()
	foreign.Annotations[WeightAnnotation] = "100/" + digest + "/mine.1"
	if err := cl.Update(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	ev.rows = []Evidence{{Epoch: cohort(uid, "r1.3"), Backend: uid, Started: 100, OK: 50, Failed: 50}}
	if d, err := driver(cl).Step(ctx, key); !errors.Is(err, ErrForeignWeight) || d.Action != ActionWait {
		t.Fatalf("Step on a foreign weight = %s, %v", d.Action, err)
	}
	obj, _ = read()
	obj.Annotations[WeightAnnotation] = "100/" + digest + "/" + cohort(string(obj.UID), "r1.3")
	if err := cl.Update(ctx, obj); err != nil {
		t.Fatal(err)
	}

	// The candidate fails after 100 percent while the old revision answers from one replica of the two it had.
	// Its object is as Ready as before, and that is not asked.
	prover.answering["m"] = 1
	asked := prover.asked["m"]
	d := step(ActionFreeze)
	obj, s = read()
	if d.Verdict != VerdictFail || s.Phase != PhaseFrozen || !s.RollbackDue || obj.Annotations[WeightAnnotation] != "100/"+digest+"/"+cohort(string(obj.UID), "r1.3") || prover.asked["m"] != asked+1 {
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
	if obj.Annotations[WeightAnnotation] != "0/"+digest+"/"+cohort(string(obj.UID), "r1.4") || s.Phase != PhaseRolledBack || s.Affected() != 50 {
		t.Fatalf("after the rollback: weight %q, affected %d, record %+v", obj.Annotations[WeightAnnotation], s.Affected(), s)
	}
	step(ActionWait)
}

// What starts, stops and ends a release, on a real API server.
func TestStartAbortAndCloseOnAnAPIServer(t *testing.T) {
	ctx, cl := apiServer(t)
	now := t0
	clock := func() time.Time { return now }
	ev := &fakeEvidence{gateways: []string{"gw-a@1"}}
	prover := &fakeProver{now: clock, artifact: map[string]string{}, answering: map[string]int{}, asked: map[string]int{}}
	dr := &Driver{Client: cl, Evidence: ev, Budget: &fakeBudget{state: BudgetOK}, Prover: prover, Now: clock}
	plan := Plan{Steps: []Step{{10, time.Minute}, {100, time.Minute}}, MinSamples: 20, MaxErrorPermille: 50, Grace: 30 * time.Second, ProofMaxAge: time.Minute}
	key := func(name string) types.NamespacedName { return types.NamespacedName{Namespace: "default", Name: name} }
	create := func(model, name string, edit func(*platformv1.InferenceDeployment)) *platformv1.InferenceDeployment {
		t.Helper()
		d := deployment(model, name, "s3://models/"+name)
		if edit != nil {
			edit(d)
		}
		if err := cl.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
		prover.artifact[name], prover.answering[name] = "rev-"+name, 2
		return d
	}
	begin := func(candidate, stable, release string) error {
		_, err := dr.Begin(ctx, key(candidate), stable, release, plan, "rev-"+candidate, "")
		return err
	}
	refused := func(what string, err error, words string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), words) {
			t.Fatalf("%s: want a refusal that says %q, got %v", what, words, err)
		}
	}
	state := func(name string) (*platformv1.InferenceDeployment, State) {
		t.Helper()
		var d platformv1.InferenceDeployment
		if err := cl.Get(ctx, key(name), &d); err != nil {
			t.Fatal(err)
		}
		s, _, err := ReadState(&d)
		if err != nil {
			t.Fatal(err)
		}
		return &d, s
	}

	// The API server stamps creation to the second, so the names decide the order of two objects made in one.
	create("a", "a-1", nil)
	time.Sleep(1100 * time.Millisecond)
	create("a", "a-2", nil)

	// A release moves traffic from the older deployment to the younger, so of two that name each other only one can begin.
	refused("the older deployment as the candidate", begin("a-1", "a-2", "r1"), "is not older than")
	// Neither object may be one whose weight anybody could write.
	for _, name := range []string{"a-1", "a-2"} {
		d, _ := state(name)
		delete(d.Labels, OwnerLabel)
		if err := cl.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		refused("with "+name+" not handed over", begin("a-2", "a-1", "r1"), OwnerLabel)
		d.Labels = map[string]string{OwnerLabel: OwnerValue}
		if err := cl.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := begin("a-2", "a-1", "r1"); err != nil {
		t.Fatal(err)
	}
	// With no artifact named for the old revision, it is what its replicas answered with at the start.
	if _, s := state("a-2"); s.StableArtifact != "rev-a-1" || s.CandidateArtifact != "rev-a-2" || s.StableReplicas != 2 {
		t.Fatalf("the record began as %+v", s)
	}

	// Two releases of one model at once: the second is refused, whichever objects it names.
	refused("the same pair again", begin("a-2", "a-1", "r2"), "already carries a release record")
	refused("the pair the other way round", begin("a-1", "a-2", "r2"), "already carries a release record")
	create("a", "a-3", nil)
	refused("a second candidate beside the old revision", begin("a-3", "a-1", "r2"), "other backends serve the model")
	refused("a second candidate beside the first", begin("a-3", "a-2", "r2"), "already carries a release record")
	if d, _ := state("a-3"); len(d.Annotations) != 0 {
		t.Fatalf("a refused start wrote %v", d.Annotations)
	}
	if err := cl.Delete(ctx, deployment("a", "a-3", "")); err != nil {
		t.Fatal(err)
	}
	// Another model in the namespace is nobody's third backend.
	create("b", "b-1", nil)

	// A person aborts while the old revision cannot be proven: the weight stays, and the rollback is owed.
	prover.answering["a-1"] = 1
	d, err := dr.Abort(ctx, key("a-2"))
	if err != nil || d.Action != ActionFreeze || d.Reason != ReasonUnproven {
		t.Fatalf("Abort with the old revision unproven = %s (%s), %v", d.Action, d.Reason, err)
	}
	obj, s := state("a-2")
	digest := ArtifactDigest(&obj.Spec)
	if obj.Annotations[WeightAnnotation] != "10/"+digest+"/"+cohort(string(obj.UID), "r1.1") || s.Phase != PhaseFrozen || !s.RollbackDue || s.Cause != ReasonAborted {
		t.Fatalf("after the abort: weight %q, record %+v", obj.Annotations[WeightAnnotation], s)
	}
	// The loop, started again or not, pays it once the old revision answers from all it had.
	prover.answering["a-1"] = 2
	now = now.Add(5 * time.Second)
	if d, err := dr.Step(ctx, key("a-2")); err != nil || d.Action != ActionRollBack || d.Reason != ReasonAborted {
		t.Fatalf("the owed rollback = %s (%s), %v", d.Action, d.Reason, err)
	}
	if obj, s = state("a-2"); obj.Annotations[WeightAnnotation] != "0/"+digest+"/"+cohort(string(obj.UID), "r1.2") || s.Phase != PhaseRolledBack || s.Cause != ReasonAborted {
		t.Fatalf("after the rollback: weight %q, record %+v", obj.Annotations[WeightAnnotation], s)
	}
	// A release that is over is not aborted again, and one that was rolled back is not closed.
	if d, err := dr.Abort(ctx, key("a-2")); err != nil || d.Action != ActionWait {
		t.Fatalf("Abort after the rollback = %s, %v", d.Action, err)
	}
	refused("closing a release that was rolled back", dr.Close(ctx, key("a-2")), "no release that completed")

	// An abort with the old revision proven rolls back at once.
	create("c", "c-1", nil)
	time.Sleep(1100 * time.Millisecond)
	create("c", "c-2", nil)
	if err := begin("c-2", "c-1", "r1"); err != nil {
		t.Fatal(err)
	}
	if d, err := dr.Abort(ctx, key("c-2")); err != nil || d.Action != ActionRollBack || d.Next.Weight() != 0 {
		t.Fatalf("Abort = %s, %v", d.Action, err)
	}

	// Every reading was asked for the model of the release it was for.
	if slices.ContainsFunc(ev.models, func(m string) bool { return m != "a" && m != "c" }) || !slices.Contains(ev.models, "a") || !slices.Contains(ev.models, "c") {
		t.Fatalf("the readings were asked for the models %v", ev.models)
	}

	// An object made again under the old revision's name takes its traffic, and nobody has asked it what it serves.
	//
	// Mutation that turns this red: tell the old revision from another backend by its name.
	create("again", "again-1", nil)
	time.Sleep(1100 * time.Millisecond)
	create("again", "again-2", nil)
	if err := begin("again-2", "again-1", "r1"); err != nil {
		t.Fatal(err)
	}
	obj, s = state("again-2")
	if n, err := dr.others(ctx, obj, s.Stable); err != nil || n != 0 {
		t.Fatalf("%d other backends beside the two of the release, %v", n, err)
	}
	// The old revision keeps its UID when its image is changed in place, and it takes the rest of the requests all the same.
	//
	// Mutation that turns this red: tell the old revision from another backend by its UID alone.
	changed, _ := state("again-1")
	image := changed.Spec.Image
	for _, c := range []struct {
		image string
		want  int
	}{{"engine:changed", 1}, {image, 0}} {
		changed.Spec.Image = c.image
		if err := cl.Update(ctx, changed); err != nil {
			t.Fatal(err)
		}
		if n, err := dr.others(ctx, obj, s.Stable); err != nil || n != c.want {
			t.Fatalf("%d other backends with the old revision on %s, want %d, %v", n, c.image, c.want, err)
		}
	}
	if err := cl.Delete(ctx, deployment("again", "again-1", "")); err != nil {
		t.Fatal(err)
	}
	create("again", "again-1", nil)
	if n, err := dr.others(ctx, obj, s.Stable); err != nil || n != 1 {
		t.Fatalf("%d other backends with the old revision made again, %v", n, err)
	}

	// A release whose object was taken back from the release identity is not driven on: its weight is anybody's to write now.
	create("e", "e-1", nil)
	time.Sleep(1100 * time.Millisecond)
	create("e", "e-2", nil)
	if err := begin("e-2", "e-1", "r1"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"e-2", "e-1"} {
		d, _ := state(name)
		delete(d.Labels, OwnerLabel)
		if err := cl.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		before, _ := state("e-2")
		now = now.Add(time.Hour)
		if _, err := dr.Step(ctx, key("e-2")); !errors.Is(err, ErrNotOwned) {
			t.Fatalf("Step with %s taken back: %v", name, err)
		}
		if _, err := dr.Abort(ctx, key("e-2")); !errors.Is(err, ErrNotOwned) {
			t.Fatalf("Abort with %s taken back: %v", name, err)
		}
		if after, _ := state("e-2"); after.ResourceVersion != before.ResourceVersion {
			t.Fatalf("with %s taken back the candidate was written", name)
		}
		now = now.Add(-time.Hour)
		d, _ = state(name)
		d.Labels = map[string]string{OwnerLabel: OwnerValue}
		if err := cl.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if d, err := dr.Step(ctx, key("e-2")); err != nil || d.Action != ActionWait {
		t.Fatalf("Step once both were handed over again = %s, %v", d.Action, err)
	}

	// An old revision whose replicas name no artifact is nothing a rollback could be held to.
	create("f", "f-1", nil)
	time.Sleep(1100 * time.Millisecond)
	create("f", "f-2", nil)
	prover.artifact["f-1"] = ""
	refused("an old revision that names no artifact", begin("f-2", "f-1", "r1"), "no proof that every replica of the old revision")
	prover.artifact["f-1"] = "rev-f-1"
	// The first step begins when its weight is written, which is after the gateways were read.
	ev.takes = func() { now = now.Add(7 * time.Second) }
	if err := begin("f-2", "f-1", "r1"); err != nil {
		t.Fatal(err)
	}
	if _, s := state("f-2"); !s.StepSince.Equal(now) || !s.Since.Equal(now) {
		t.Fatalf("the first step is stamped %s, and the weight was written at %s", s.StepSince, now)
	}
	// And a reading that outlasts the proofs leaves nothing to start on.
	create("g", "g-1", nil)
	time.Sleep(1100 * time.Millisecond)
	create("g", "g-2", nil)
	ev.takes = func() { now = now.Add(plan.ProofMaxAge + time.Second) }
	refused("proofs that aged while the gateways were read", begin("g-2", "g-1", "r1"), "no proof")
	ev.takes = nil

	// HoldCap admission on either of the two sets the weights aside, so no release begins and a running one stays at its weight.
	holdCap := &platformv1.InferenceAdmission{Mode: platformv1.AdmissionModeHoldCap, MaxHold: &metav1.Duration{Duration: 5 * time.Second}}
	admit := func(name string, a *platformv1.InferenceAdmission) {
		t.Helper()
		d, _ := state(name)
		d.Spec.Admission = a
		if err := cl.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	// The API server takes HoldCap only on one replica of the engine it was measured on.
	measured := func(d *platformv1.InferenceDeployment) {
		d.Spec.Replicas, d.Spec.Model.StorageURI = 1, "hf://Qwen/Qwen2.5-1.5B-Instruct"
		d.Spec.Image = platformv1.VLLMV0271Image
		d.Spec.Engine = &platformv1.InferenceEngine{VLLM: &platformv1.VLLMEngine{Profile: platformv1.VLLMProfileV0271A10G, ModelRevision: strings.Repeat("a", 40)}}
	}
	create("h", "h-1", measured)
	time.Sleep(1100 * time.Millisecond)
	held := create("h", "h-2", measured)
	for _, name := range []string{"h-1", "h-2"} {
		admit(name, holdCap)
		refused("HoldCap on "+name, begin("h-2", "h-1", "r1"), "asks for HoldCap admission")
		admit(name, nil)
	}
	if err := begin("h-2", "h-1", "r1"); err != nil {
		t.Fatal(err)
	}
	look := func(want Action, reason string) {
		t.Helper()
		now = now.Add(time.Minute)
		_, s := state("h-2")
		ev.rows = nil
		for _, seq := range []int{s.Seq - 1, s.Seq} {
			ev.rows = append(ev.rows, Evidence{Epoch: s.Epoch(seq), Backend: string(held.UID), Started: 100, OK: 100, Left: true, CoveredSince: t0.Add(-time.Hour)})
		}
		if d, err := dr.Step(ctx, key("h-2")); err != nil || d.Action != want || d.Reason != reason {
			t.Fatalf("Step = %s (%q), %v; want %s (%q)", d.Action, d.Reason, err, want, reason)
		}
	}
	look(ActionCloseEpoch, ReasonSettling)
	admit("h-1", holdCap)
	look(ActionHold, ReasonWeightsSetAside)
	admit("h-1", nil)
	admit("h-2", holdCap)
	look(ActionWait, ReasonWeightsSetAside)
	admit("h-2", nil)
	look(ActionAdvance, "")
	ev.rows = nil

	// A release that completed is closed only when its candidate is the model's one deployment.
	create("d", "d-1", nil)
	time.Sleep(1100 * time.Millisecond)
	cand := create("d", "d-2", nil)
	if err := begin("d-2", "d-1", "r1"); err != nil {
		t.Fatal(err)
	}
	refused("closing a release that is running", dr.Close(ctx, key("d-2")), "no release that completed")
	uid := string(cand.UID)
	good := func(epoch string) Evidence {
		return Evidence{Epoch: epoch, Backend: uid, Started: 100, OK: 100, Left: true, CoveredSince: t0.Add(-time.Hour)}
	}
	for _, want := range []Action{ActionCloseEpoch, ActionAdvance, ActionCloseEpoch, ActionComplete} {
		now = now.Add(time.Minute)
		_, s := state("d-2")
		ev.rows = []Evidence{good(s.Epoch(s.Seq - 1)), good(s.Epoch(s.Seq))}
		if d, err := dr.Step(ctx, key("d-2")); err != nil || d.Action != want {
			t.Fatalf("Step = %s (%s), %v; want %s", d.Action, d.Reason, err, want)
		}
	}
	// A completed release is not aborted: its rollback is a release of its own.
	if d, err := dr.Abort(ctx, key("d-2")); err != nil || d.Action != ActionWait {
		t.Fatalf("Abort after completion = %s, %v", d.Action, err)
	}
	refused("closing with the old revision still there", dr.Close(ctx, key("d-2")), "other deployments serve the model")
	// The candidate cannot be the old revision of the next release while it carries this one.
	create("d", "d-3", nil)
	refused("the next release before the close", begin("d-3", "d-2", "r2"), "already carries a release record")
	for _, name := range []string{"d-1", "d-3"} {
		if err := cl.Delete(ctx, deployment("d", name, "")); err != nil {
			t.Fatal(err)
		}
	}
	if err := dr.Close(ctx, key("d-2")); err != nil {
		t.Fatal(err)
	}
	if obj, _ := state("d-2"); obj.Annotations[WeightAnnotation] != "" || obj.Annotations[RecordAnnotation] != "" {
		t.Fatalf("after the close the candidate carries %v", obj.Annotations)
	}
	// And then it can.
	time.Sleep(1100 * time.Millisecond)
	create("d", "d-4", nil)
	if err := begin("d-4", "d-2", "r2"); err != nil {
		t.Fatalf("the next release after the close: %v", err)
	}
}
