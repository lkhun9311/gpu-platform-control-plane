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

package controller

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// finishContract is a reconciler over a fake API holding one MLTrainingJob and whatever else the case needs.
type finishContract struct {
	t   *testing.T
	c   client.WithWatch
	r   *MLTrainingJobReconciler
	key types.NamespacedName
}

func newFinishContract(t *testing.T, mltj *platformv1.MLTrainingJob, funcs interceptor.Funcs, objs ...client.Object) *finishContract {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, platformv1.AddToScheme, kueuev1beta1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	mltj.Finalizers = []string{mlTrainingJobFinalizer}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objs, mltj)...).
		WithStatusSubresource(&platformv1.MLTrainingJob{}).
		WithIndex(&kueuev1beta1.Workload{}, WorkloadJobRefIndex, indexWorkloadByJobRef).
		WithInterceptorFuncs(funcs).Build()
	return &finishContract{t: t, c: c, r: &MLTrainingJobReconciler{Client: c, Scheme: scheme},
		key: types.NamespacedName{Name: mltj.Name, Namespace: mltj.Namespace}}
}

func (f *finishContract) pass(n int) *platformv1.MLTrainingJob {
	f.t.Helper()
	for range n {
		if _, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: f.key}); err != nil {
			f.t.Fatalf("reconcile: %v", err)
		}
	}
	var got platformv1.MLTrainingJob
	if err := f.c.Get(context.Background(), f.key, &got); err != nil {
		f.t.Fatal(err)
	}
	return &got
}

func foreignJob(key types.NamespacedName) *batchv1.Job {
	return &batchv1.Job{
		Name: key.Name, Namespace: key.Namespace, UID: "foreign-job", CreationTimestamp: metav1.Now(),
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "x", Image: "busybox"}},
		}}},
	}
}

// A restartable job that ended stays ended through a name conflict, as a job without restarts has since #703.
// Mutation that must turn this red: keep the finished status only for a job that does not restart in refuseForeignJob.
func TestARestartableJobThatEndedIsNotRunAgainAfterANameConflict(t *testing.T) {
	for name, ended := range map[string]func(*platformv1.MLTrainingJob){
		"succeeded": func(m *platformv1.MLTrainingJob) {
			m.Status.Phase = mltjPhaseSucceeded
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: mltjCondAdmitted, Status: metav1.ConditionTrue, Reason: "JobComplete"})
		},
		// What a controller before this rule left of a job that had succeeded.
		// Mutation that must turn this red: read only RestartsExhausted as the end of a Failed job.
		"succeeded and marked failed by an earlier controller": func(m *platformv1.MLTrainingJob) {
			m.Status.Phase = mltjPhaseFailed
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: mltjCondAdmitted, Status: metav1.ConditionTrue, Reason: "JobComplete"})
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: mltjCondSynced, Status: metav1.ConditionFalse, Reason: mltjReasonConflict})
		},
		"restarts exhausted": func(m *platformv1.MLTrainingJob) {
			m.Status.Phase = mltjPhaseFailed
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: mltjCondSynced, Status: metav1.ConditionFalse, Reason: mltjReasonRestartsExhausted})
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := &platformv1.MLTrainingJob{
				Name: "ddp", Namespace: "team-r", UID: "mltj-uid",
				Spec: platformv1.MLTrainingJobSpec{
					Queue: "team-a", Image: "busybox", Command: []string{"python", "train.py"},
					GPUCount: 1, Parallelism: 2, Completions: 2,
					Distributed: &platformv1.Distributed{MaxRestarts: 2},
				},
			}
			// The last attempt stays Active in status after its Job has ended.
			m.Status.Attempts = []platformv1.TrainingAttempt{{Number: 1, State: attemptActive, JobUID: "owned-job-uid"}}
			ended(m)
			want := m.Status.Phase
			// The owned Job is gone and something else took the name.
			f := newFinishContract(t, m, interceptor.Funcs{}, foreignJob(types.NamespacedName{Name: "ddp", Namespace: "team-r"}))
			if got := f.pass(1); got.Status.Phase != want {
				t.Fatalf("phase = %s while the foreign Job holds the name, want it left %s", got.Status.Phase, want)
			}
			if err := f.c.Delete(context.Background(), foreignJob(f.key)); err != nil {
				t.Fatal(err)
			}
			got := f.pass(12)
			if err := f.c.Get(context.Background(), f.key, &batchv1.Job{}); !apierrors.IsNotFound(err) {
				t.Fatalf("the ended job was run again: a Job exists and the status holds %d attempts (err %v)", len(got.Status.Attempts), err)
			}
			if got.Status.Phase != want || len(got.Status.Attempts) != 1 {
				t.Fatalf("phase = %s attempts = %d, want %s and the one attempt", got.Status.Phase, len(got.Status.Attempts), want)
			}
		})
	}
}

// Once the conflict is over and the job's own Job exists, JobSynced stops saying JobConflict.
// Mutation that must turn this red: drop the JobSynced reset from writeMLTJPhase.
func TestJobSyncedIsTrueAgainOnceTheNameConflictIsOver(t *testing.T) {
	m := &platformv1.MLTrainingJob{
		Name: "train", Namespace: "team-s", UID: "mltj-uid",
		Spec: platformv1.MLTrainingJobSpec{Queue: "team-a", Image: "busybox", GPUCount: 1, Parallelism: 1, Completions: 1},
	}
	f := newFinishContract(t, m, interceptor.Funcs{}, foreignJob(types.NamespacedName{Name: "train", Namespace: "team-s"}))
	got := f.pass(1)
	if c := meta.FindStatusCondition(got.Status.Conditions, mltjCondSynced); c == nil || c.Status != metav1.ConditionFalse || c.Reason != mltjReasonConflict {
		t.Fatalf("JobSynced = %+v during the conflict, want False with %s", c, mltjReasonConflict)
	}
	if err := f.c.Delete(context.Background(), foreignJob(f.key)); err != nil {
		t.Fatal(err)
	}
	got = f.pass(2)
	var job batchv1.Job
	if err := f.c.Get(context.Background(), f.key, &job); err != nil || !metav1.IsControlledBy(&job, got) {
		t.Fatalf("the job's own Job was not created after the conflict: %v", err)
	}
	c := meta.FindStatusCondition(got.Status.Conditions, mltjCondSynced)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != mltjReasonJobSynced {
		t.Fatalf("phase is %s with the Job in place, and JobSynced is %+v", got.Status.Phase, c)
	}
}

// A Job the API server refuses as invalid is reported on the object, not retried without a word.
// Mutation that must turn this red: return the invalid error from Reconcile as before.
func TestAJobTheAPIServerRefusesAsInvalidIsReportedInStatus(t *testing.T) {
	m := &platformv1.MLTrainingJob{
		Name: "train", Namespace: "team-n", UID: "mltj-uid",
		Spec: platformv1.MLTrainingJobSpec{Queue: "team-a", Image: "busybox", GPUCount: 1, Parallelism: 1, Completions: 1},
	}
	refused := true
	f := newFinishContract(t, m, interceptor.Funcs{
		Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*batchv1.Job); ok && refused {
				return apierrors.NewInvalid(batchv1.SchemeGroupVersion.WithKind("Job").GroupKind(), obj.GetName(), field.ErrorList{
					field.Invalid(field.NewPath("spec", "template", "labels"), obj.GetName(), "must be no more than 63 bytes")})
			}
			return w.Create(ctx, obj, opts...)
		},
	})
	got := f.pass(2)
	c := meta.FindStatusCondition(got.Status.Conditions, mltjCondSynced)
	if got.Status.Phase != mltjPhaseFailed || c == nil || c.Reason != mltjReasonJobInvalid || !strings.Contains(c.Message, "must be no more than 63 bytes") {
		t.Fatalf("phase %q JobSynced %+v, want Failed with %s and the API server's reason", got.Status.Phase, c, mltjReasonJobInvalid)
	}
	// It recovers like a conflict does, once the Job can be created.
	refused = false
	got = f.pass(2)
	if c := meta.FindStatusCondition(got.Status.Conditions, mltjCondSynced); got.Status.Phase == mltjPhaseFailed || c.Status != metav1.ConditionTrue {
		t.Fatalf("phase %q JobSynced %+v after the Job could be created", got.Status.Phase, c)
	}
}

// A refused update is not a refused create: the Job exists and may be running, so the job is not marked Failed.
// Mutation that must turn this red: mark every invalid error from the sync as JobInvalid.
func TestARefusedJobUpdateIsNotReportedAsAJobThatCouldNotBeCreated(t *testing.T) {
	m := &platformv1.MLTrainingJob{
		Name: "train", Namespace: "team-n", UID: "mltj-uid",
		Spec: platformv1.MLTrainingJobSpec{Queue: "team-a", Image: "busybox", GPUCount: 1, Parallelism: 1, Completions: 1},
	}
	refuse := false
	f := newFinishContract(t, m, interceptor.Funcs{
		Update: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*batchv1.Job); ok && refuse {
				return apierrors.NewInvalid(batchv1.SchemeGroupVersion.WithKind("Job").GroupKind(), obj.GetName(), field.ErrorList{
					field.Invalid(field.NewPath("spec", "completions"), 2, "field is immutable")})
			}
			return w.Update(ctx, obj, opts...)
		},
	})
	f.pass(1)
	var live platformv1.MLTrainingJob
	if err := f.c.Get(context.Background(), f.key, &live); err != nil {
		t.Fatal(err)
	}
	live.Spec.Completions, live.Spec.Parallelism = 2, 2
	if err := f.c.Update(context.Background(), &live); err != nil {
		t.Fatal(err)
	}
	refuse = true
	if _, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: f.key}); err == nil || !apierrors.IsInvalid(err) {
		t.Fatalf("err = %v, want the refused update returned", err)
	}
	if err := f.c.Get(context.Background(), f.key, &live); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(live.Status.Conditions, mltjCondSynced); live.Status.Phase == mltjPhaseFailed || c != nil {
		t.Fatalf("phase %q JobSynced %+v for a Job that exists", live.Status.Phase, c)
	}
}

// The API server echoes the value it refused, and the condition that reports it stays inside its own limit.
func TestARefusedJobCreateIsReportedInABoundedMessage(t *testing.T) {
	m := &platformv1.MLTrainingJob{
		Name: "train", Namespace: "team-n", UID: "mltj-uid",
		Spec: platformv1.MLTrainingJobSpec{Queue: "team-a", Image: "busybox", GPUCount: 1, Parallelism: 1, Completions: 1},
	}
	f := newFinishContract(t, m, interceptor.Funcs{
		Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*batchv1.Job); ok {
				return apierrors.NewInvalid(batchv1.SchemeGroupVersion.WithKind("Job").GroupKind(), obj.GetName(), field.ErrorList{
					field.Invalid(field.NewPath("metadata", "labels"), strings.Repeat("q", 40000), "must be no more than 63 bytes")})
			}
			return w.Create(ctx, obj, opts...)
		},
	})
	got := f.pass(1)
	c := meta.FindStatusCondition(got.Status.Conditions, mltjCondSynced)
	if c == nil || c.Reason != mltjReasonJobInvalid || len(c.Message) > maxConditionMessage+3 {
		t.Fatalf("JobSynced = %+v, want %s with a message of at most %d characters", c, mltjReasonJobInvalid, maxConditionMessage+3)
	}
}

// A pass that holds no Job cannot say a recorded conflict is over, so JobSynced stays as it was.
// Mutation that must turn this red: reset JobSynced in every status write, with or without the Job.
func TestJobSyncedIsNotResetByAPassWithoutTheJob(t *testing.T) {
	m := &platformv1.MLTrainingJob{
		Name: "ddp", Namespace: "team-s", UID: "mltj-uid",
		Spec: platformv1.MLTrainingJobSpec{
			Queue: "team-a", Image: "busybox", GPUCount: 1, Parallelism: 2, Completions: 2,
			Distributed: &platformv1.Distributed{WorldSize: 2},
		},
	}
	m.Status.Phase = mltjPhaseFailed
	meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: mltjCondSynced, Status: metav1.ConditionFalse, Reason: mltjReasonConflict})
	// The Job's name is free again, and a Service nobody here owns still holds the rendezvous name.
	foreign := &corev1.Service{Name: RendezvousServiceName(m), Namespace: m.Namespace, UID: "foreign-svc"}
	f := newFinishContract(t, m, interceptor.Funcs{}, foreign)
	got := f.pass(2)
	if err := f.c.Get(context.Background(), f.key, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a Job was created behind a foreign rendezvous Service (err %v)", err)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, mltjCondSynced); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("JobSynced = %+v with no Job in place", c)
	}
}
