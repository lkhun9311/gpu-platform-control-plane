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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// Cases the adversarial review of #703 raised against the first version of the ownership fix.
var _ = Describe("child ownership, review cases", func() {
	ctx := context.Background()
	key := types.NamespacedName{Name: "reviewed", Namespace: "team-r"}

	newInfD := func() *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: key.Name, Namespace: key.Namespace, UID: "infd-uid",
			Spec: platformv1.InferenceDeploymentSpec{
				Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
				Image: "vllm/vllm-openai:test", Replicas: 1, Port: 8080,
			},
		}
	}
	newBase := func(objs ...client.Object) client.WithWatch {
		return fake.NewClientBuilder().
			WithScheme(k8sClient.Scheme()).
			WithObjects(objs...).
			WithStatusSubresource(&platformv1.InferenceDeployment{}, &platformv1.MLTrainingJob{}).
			WithIndex(&kueuev1beta1.Workload{}, WorkloadJobRefIndex, indexWorkloadByJobRef).
			WithGlobalResourceVersionCounter().
			Build()
	}
	reconcileInfD := func(c client.Client, reader client.Reader) error {
		_, err := (&InferenceDeploymentReconciler{Client: c, Scheme: c.Scheme(), APIReader: reader}).Reconcile(ctx, reconcile.Request{NamespacedName: key})
		return err
	}

	// A cache that has not caught up answers the same stale copy, so the read after a refused update has to go around it.
	// Here the cache still shows the owned Deployment while the API server already holds a foreign one.
	// Mutation that must turn this red: re-read through the client instead of the reader in recheckOwnedChild.
	It("decides after a refused update on an uncached read, not the stale cache", func() {
		base := newBase(newInfD())
		Expect(reconcileInfD(base, nil)).To(Succeed())
		var stale appsv1.Deployment
		Expect(base.Get(ctx, key, &stale)).To(Succeed())
		stale.Spec.Template.Spec.Containers[0].Image = "drifted"
		Expect(base.Delete(ctx, &appsv1.Deployment{Name: key.Name, Namespace: key.Namespace})).To(Succeed())
		labels := map[string]string{"owner": "someone-else"}
		foreign := &appsv1.Deployment{
			Name: key.Name, Namespace: key.Namespace, UID: "foreign-dep", Labels: labels,
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "x", Image: "busybox"}}},
				},
			},
		}
		Expect(base.Create(ctx, foreign)).To(Succeed())

		var refused int
		cached := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, w client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if d, ok := obj.(*appsv1.Deployment); ok && k == key {
					stale.DeepCopyInto(d)
					return nil
				}
				return w.Get(ctx, k, obj, opts...)
			},
			Update: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				err := w.Update(ctx, obj, opts...)
				if _, ok := obj.(*appsv1.Deployment); ok && apierrors.IsConflict(err) {
					refused++
				}
				return err
			},
		})
		var uncachedReads int
		reader := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, w client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok && k == key {
					uncachedReads++
				}
				return w.Get(ctx, k, obj, opts...)
			},
		})
		Expect(reconcileInfD(cached, reader)).To(Succeed())
		Expect(refused).To(Equal(1), "the stale update was not refused, so the re-read was never reached")
		Expect(uncachedReads).To(Equal(1))
		var got platformv1.InferenceDeployment
		Expect(base.Get(ctx, key, &got)).To(Succeed())
		Expect(meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonConflict))
		var cur appsv1.Deployment
		Expect(base.Get(ctx, key, &cur)).To(Succeed())
		Expect(cur.UID).To(Equal(types.UID("foreign-dep")))
		Expect(cur.Spec.Template.Spec.Containers[0].Image).To(Equal("busybox"))
	})

	// The Service check comes first so its reason wins, and it must not also freeze the owned Deployment.
	// Mutation that must turn this red: return on the Service conflict before the Deployment sync.
	It("still scales the owned Deployment down while a foreign Service holds the name", func() {
		base := newBase(newInfD())
		Expect(reconcileInfD(base, nil)).To(Succeed())
		Expect(base.Delete(ctx, &corev1.Service{Name: key.Name, Namespace: key.Namespace})).To(Succeed())
		Expect(base.Create(ctx, &corev1.Service{
			Name: key.Name, Namespace: key.Namespace, UID: "foreign-svc",
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "x", Port: 9999}}},
		})).To(Succeed())
		var d platformv1.InferenceDeployment
		Expect(base.Get(ctx, key, &d)).To(Succeed())
		d.Spec.Replicas = 0
		Expect(base.Update(ctx, &d)).To(Succeed())

		Expect(reconcileInfD(base, nil)).To(Succeed())
		var dep appsv1.Deployment
		Expect(base.Get(ctx, key, &dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(0)))
		Expect(base.Get(ctx, key, &d)).To(Succeed())
		Expect(meta.FindStatusCondition(d.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonServiceConflict))
	})

	// The parent the mutation came from may be as stale as the refused child, so an owned child is not written again.
	// Mutation that must turn this red: return the owned child from recheckOwnedChild and update it.
	It("requeues rather than rewrites an owned child that changed under the update", func() {
		external := newInfD()
		external.Spec.ReplicasOwner = platformv1.ReplicasOwnerExternal
		base := newBase(external)
		Expect(reconcileInfD(base, nil)).To(Succeed())
		var dep appsv1.Deployment
		Expect(base.Get(ctx, key, &dep)).To(Succeed())
		dep.Spec.Template.Spec.Containers[0].Image = "drifted"
		Expect(base.Update(ctx, &dep)).To(Succeed())

		updates := 0
		c := interceptor.NewClient(base, interceptor.Funcs{
			Update: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					updates++
					if updates == 1 {
						// Another writer lands between the read and this update, on the same owned Deployment.
						var cur appsv1.Deployment
						Expect(w.Get(ctx, key, &cur)).To(Succeed())
						cur.Annotations = map[string]string{"autoscaler": "scaled"}
						cur.Spec.Replicas = new(int32(4))
						Expect(w.Update(ctx, &cur)).To(Succeed())
					}
				}
				return w.Update(ctx, obj, opts...)
			},
		})
		err := reconcileInfD(c, nil)
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "the refused update was not returned: %v", err)
		Expect(updates).To(Equal(1), "the owned child was written again from the same parent")
		Expect(base.Get(ctx, key, &dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(4)))
		Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("drifted"))

		// The next reconcile reads the fresh child and corrects only what it owns.
		Expect(reconcileInfD(base, nil)).To(Succeed())
		Expect(base.Get(ctx, key, &dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(4)))
		Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("vllm/vllm-openai:test"))
	})

	// The cache may still miss a Service the API server already refused a create over.
	// A recorded ServiceConflict cleared on that miss would reopen routing to the foreign Service.
	// Mutation that must turn this red: drop the uncached re-check of a recorded ServiceConflict.
	It("keeps a recorded ServiceConflict when only the cache misses the foreign Service", func() {
		base := newBase(newInfD(), &corev1.Service{
			Name: key.Name, Namespace: key.Namespace, UID: "foreign-svc",
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "x", Port: 9999}}},
		})
		Expect(reconcileInfD(base, nil)).To(Succeed())
		// The first reconcile synced an owned Deployment, which a foreign one now replaces.
		Expect(base.Delete(ctx, &appsv1.Deployment{Name: key.Name, Namespace: key.Namespace})).To(Succeed())
		labels := map[string]string{"owner": "someone-else"}
		Expect(base.Create(ctx, &appsv1.Deployment{
			Name: key.Name, Namespace: key.Namespace, UID: "foreign-dep-2",
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "x", Image: "busybox"}}},
				},
			},
		})).To(Succeed())
		missing := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, w client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Service); ok && k == key {
					return apierrors.NewNotFound(corev1.Resource("services"), k.Name)
				}
				return w.Get(ctx, k, obj, opts...)
			},
		})
		Expect(reconcileInfD(missing, base)).To(Succeed())
		var d platformv1.InferenceDeployment
		Expect(base.Get(ctx, key, &d)).To(Succeed())
		Expect(meta.FindStatusCondition(d.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonServiceConflict))
	})

	// A Deployment sync that keeps failing used to return before anything recorded the foreign Service.
	// Mutation that must turn this red: drop the early markDegraded on svcConflict.
	It("records a foreign Service before a Deployment sync that fails", func() {
		base := newBase(newInfD())
		Expect(reconcileInfD(base, nil)).To(Succeed())
		var d platformv1.InferenceDeployment
		Expect(base.Get(ctx, key, &d)).To(Succeed())
		meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: infdCondAvailable, Status: metav1.ConditionTrue, Reason: infdReasonAvailable})
		Expect(base.Status().Update(ctx, &d)).To(Succeed())
		Expect(base.Delete(ctx, &corev1.Service{Name: key.Name, Namespace: key.Namespace})).To(Succeed())
		Expect(base.Create(ctx, &corev1.Service{
			Name: key.Name, Namespace: key.Namespace, UID: "foreign-svc",
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "x", Port: 9999}}},
		})).To(Succeed())
		var dep appsv1.Deployment
		Expect(base.Get(ctx, key, &dep)).To(Succeed())
		dep.Spec.Template.Spec.Containers[0].Image = "drifted"
		Expect(base.Update(ctx, &dep)).To(Succeed())

		c := interceptor.NewClient(base, interceptor.Funcs{
			Update: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return apierrors.NewForbidden(appsv1.Resource("deployments"), key.Name, fmt.Errorf("denied by a webhook"))
				}
				return w.Update(ctx, obj, opts...)
			},
		})
		Expect(reconcileInfD(c, nil)).NotTo(Succeed())
		Expect(base.Get(ctx, key, &d)).To(Succeed())
		Expect(meta.FindStatusCondition(d.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonServiceConflict))
	})

	// Matching the UID alone would update a child whose controller reference names another kind under that UID.
	// Mutation that must turn this red: compare the UID alone in controlledBy.
	It("refuses, as a conflict, a child whose controller reference matches the UID but not the kind", func() {
		base := newBase(newInfD())
		Expect(reconcileInfD(base, nil)).To(Succeed())
		var dep appsv1.Deployment
		Expect(base.Get(ctx, key, &dep)).To(Succeed())
		dep.OwnerReferences[0].Kind = "SomethingElse"
		dep.Spec.Template.Spec.Containers[0].Image = "drifted"
		Expect(base.Update(ctx, &dep)).To(Succeed())

		Expect(reconcileInfD(base, nil)).To(Succeed())
		Expect(base.Get(ctx, key, &dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("drifted"))
		Expect(dep.OwnerReferences[0].Kind).To(Equal("SomethingElse"))
		var d platformv1.InferenceDeployment
		Expect(base.Get(ctx, key, &d)).To(Succeed())
		Expect(meta.FindStatusCondition(d.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonConflict))
	})

	finishedMLTJ := func() *platformv1.MLTrainingJob {
		m := &platformv1.MLTrainingJob{
			Name: key.Name, Namespace: key.Namespace, UID: "mltj-uid",
			Finalizers: []string{mlTrainingJobFinalizer},
			Spec: platformv1.MLTrainingJobSpec{
				Queue: "team-a", Image: "busybox", Command: []string{"python", "train.py"},
				GPUCount: 1, Parallelism: 1, Completions: 1,
			},
		}
		m.Status.Phase = mltjPhaseSucceeded
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: mltjCondAdmitted, Status: metav1.ConditionTrue, Reason: "JobComplete"})
		return m
	}
	// ownedJob is the finished job's own Job; the fake client sets no creationTimestamp, which the controller reads as existence.
	ownedJob := func(m *platformv1.MLTrainingJob) *batchv1.Job {
		j := BuildJob(m)
		j.UID = "owned-job"
		j.CreationTimestamp = metav1.Now()
		Expect(controllerutil.SetControllerReference(m, j, k8sClient.Scheme())).To(Succeed())
		return j
	}
	mltjAfter := func(c client.Client) (*platformv1.MLTrainingJob, error) {
		_, err := (&MLTrainingJobReconciler{Client: c, Scheme: c.Scheme()}).Reconcile(ctx, reconcile.Request{NamespacedName: key})
		var got platformv1.MLTrainingJob
		Expect(c.Get(ctx, key, &got)).To(Succeed())
		return &got, err
	}

	// A finished job's Job may be cleaned up between the first read, which still saw it, and the sync.
	// Mutation that must turn this red: pass mayCreate=true from syncPlainJob.
	It("does not run a finished training job again when its Job disappears after the first read", func() {
		m := finishedMLTJ()
		base := newBase(m, ownedJob(m))
		gets := 0
		c := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, w client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				err := w.Get(ctx, k, obj, opts...)
				if _, ok := obj.(*batchv1.Job); ok && k == key {
					gets++
					if gets == 1 {
						// The cleanup lands right after the read that saw the Job.
						Expect(w.Delete(ctx, &batchv1.Job{Name: key.Name, Namespace: key.Namespace})).To(Succeed())
					}
				}
				return err
			},
		})
		_, err := mltjAfter(c)
		Expect(err).NotTo(HaveOccurred())
		Expect(gets).To(BeNumerically(">=", 2), "the race was never staged")
		Expect(apierrors.IsNotFound(base.Get(ctx, key, &batchv1.Job{}))).To(BeTrue(), "the finished job was run again")
	})

	// A foreign Job taking a finished job's name used to mark it Failed, which mltjFinished no longer reads as finished.
	// Mutation that must turn this red: drop the mltjFinished check in refuseForeignJob.
	It("keeps a finished training job finished through a name conflict, and does not run it again after", func() {
		m := finishedMLTJ()
		foreign := &batchv1.Job{
			Name: key.Name, Namespace: key.Namespace, UID: "foreign-job", CreationTimestamp: metav1.Now(),
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "x", Image: "busybox"}},
			}}},
		}
		base := newBase(m, foreign)
		got, err := mltjAfter(base)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Status.Phase).To(Equal(mltjPhaseSucceeded))

		Expect(base.Delete(ctx, &batchv1.Job{Name: key.Name, Namespace: key.Namespace})).To(Succeed())
		_, err = mltjAfter(base)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(base.Get(ctx, key, &batchv1.Job{}))).To(BeTrue(), "the finished job was run again")
	})

	// A controller before #703 left a finished job as Failed with JobConflict and Admitted=JobComplete after a name conflict.
	// Mutation that must turn this red: drop the legacy branch in mltjFinished.
	It("reads the status an older controller left after a name conflict as finished", func() {
		m := finishedMLTJ()
		m.Status.Phase = mltjPhaseFailed
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: mltjCondSynced, Status: metav1.ConditionFalse, Reason: mltjReasonConflict})
		base := newBase(m)
		_, err := mltjAfter(base)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(base.Get(ctx, key, &batchv1.Job{}))).To(BeTrue(), "the finished job was run again")
	})

	// The restartable path deletes a stopped attempt's rendezvous Service after an ownership check on an earlier read.
	// Mutation that must turn this red: delete the Service by name again in deleteAttemptService.
	It("conditions the attempt Service delete on the copy it checked", func() {
		mltj := &platformv1.MLTrainingJob{Name: key.Name, Namespace: key.Namespace, UID: "mltj-uid"}
		svc := &corev1.Service{Name: rendezvousServiceNameFor(mltj, 1), Namespace: key.Namespace, UID: "svc-a"}
		Expect(controllerutil.SetControllerReference(mltj, svc, k8sClient.Scheme())).To(Succeed())
		base := newBase(mltj, svc)
		var stored corev1.Service
		Expect(base.Get(ctx, client.ObjectKeyFromObject(svc), &stored)).To(Succeed())
		var seen *client.DeleteOptions
		c := interceptor.NewClient(base, interceptor.Funcs{
			Delete: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				seen = &client.DeleteOptions{}
				seen.ApplyOptions(opts)
				return w.Delete(ctx, obj, opts...)
			},
		})
		Expect((&MLTrainingJobReconciler{Client: c, Scheme: c.Scheme()}).deleteAttemptService(ctx, mltj, 1)).To(Succeed())
		Expect(seen).NotTo(BeNil(), "no delete was sent")
		Expect(seen.Preconditions).NotTo(BeNil())
		Expect(seen.Preconditions.UID).NotTo(BeNil())
		Expect(*seen.Preconditions.UID).To(Equal(stored.UID))
		Expect(seen.Preconditions.ResourceVersion).NotTo(BeNil())
		Expect(*seen.Preconditions.ResourceVersion).To(Equal(stored.ResourceVersion), fmt.Sprintf("%+v", seen.Preconditions))
	})
})
