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
	"reflect"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The ownership of a child has to be decided on the copy that is written.
// A check on one read and a write on another lets an object that appeared in between be adopted: an unowned one,
// or one a previous parent of the same name still controls, because SetControllerReference matches an existing
// controller reference by group, kind and name and would rewrite its UID.
// Each case plants such an object at one point in the controller's sequence and asserts it is left exactly as planted.
// Mutation that must turn these red: restore controllerutil.CreateOrUpdate in either reconciler.
var _ = Describe("child ownership decided on the written copy", func() {
	ctx := context.Background()
	key := types.NamespacedName{Name: "raced", Namespace: "team-r"}
	const parentUID = types.UID("parent-current")
	const previousUID = types.UID("parent-previous")

	foreignLabels := map[string]string{"owner": "someone-else"}

	newParentInfD := func() *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: key.Name, Namespace: key.Namespace, UID: parentUID,
			Spec: platformv1.InferenceDeploymentSpec{
				Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
				Image: "vllm/vllm-openai:test", Replicas: 1, Port: 8080,
			},
		}
	}
	newParentMLTJ := func() *platformv1.MLTrainingJob {
		return &platformv1.MLTrainingJob{
			Name: key.Name, Namespace: key.Namespace, UID: parentUID,
			Finalizers: []string{mlTrainingJobFinalizer},
			Spec: platformv1.MLTrainingJobSpec{
				Queue: "team-a", Image: "busybox", Command: []string{"python", "train.py"},
				GPUCount: 1, Parallelism: 1, Completions: 1,
			},
		}
	}
	previousParent := func(kind string) []metav1.OwnerReference {
		return []metav1.OwnerReference{{
			APIVersion: platformv1.GroupVersion.String(), Kind: kind, Name: key.Name, UID: previousUID,
			Controller: new(true), BlockOwnerDeletion: new(true),
		}}
	}

	// childCase is one kind of child and the parent that reconciles it.
	type childCase struct {
		parentKind string
		proto      func() client.Object
		foreign    func(owners []metav1.OwnerReference) client.Object
		parent     func() client.Object
		statusSubs []client.Object
		reconcile  func(c client.Client) (reconcile.Result, error)
		// conflictReason reads the reason the parent reports for the refused child.
		conflictReason func(c client.Client) string
		// drift changes an owned child so the next reconcile has to update it.
		drift func(obj client.Object)
	}

	infdReconcile := func(c client.Client) (reconcile.Result, error) {
		return (&InferenceDeploymentReconciler{Client: c, Scheme: c.Scheme()}).Reconcile(ctx, reconcile.Request{NamespacedName: key})
	}
	infdReason := func(c client.Client) string {
		var got platformv1.InferenceDeployment
		Expect(c.Get(ctx, key, &got)).To(Succeed())
		cond := meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable)
		if cond == nil || got.Status.Phase != infdPhaseDegraded {
			return ""
		}
		return cond.Reason
	}
	mltjReconcile := func(c client.Client) (reconcile.Result, error) {
		return (&MLTrainingJobReconciler{Client: c, Scheme: c.Scheme()}).Reconcile(ctx, reconcile.Request{NamespacedName: key})
	}
	mltjReason := func(c client.Client) string {
		var got platformv1.MLTrainingJob
		Expect(c.Get(ctx, key, &got)).To(Succeed())
		cond := meta.FindStatusCondition(got.Status.Conditions, mltjCondSynced)
		if cond == nil || got.Status.Phase != mltjPhaseFailed {
			return ""
		}
		return cond.Reason
	}

	cases := map[string]childCase{
		"Deployment": {
			parentKind: "InferenceDeployment",
			proto:      func() client.Object { return &appsv1.Deployment{} },
			foreign: func(owners []metav1.OwnerReference) client.Object {
				return &appsv1.Deployment{
					Name: key.Name, Namespace: key.Namespace, UID: "foreign-child", Labels: foreignLabels, OwnerReferences: owners,
					Spec: appsv1.DeploymentSpec{
						Replicas: new(int32(7)),
						Selector: &metav1.LabelSelector{MatchLabels: foreignLabels},
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{Labels: foreignLabels},
							Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "x", Image: "busybox"}}},
						},
					},
				}
			},
			parent:         func() client.Object { return newParentInfD() },
			statusSubs:     []client.Object{&platformv1.InferenceDeployment{}},
			reconcile:      infdReconcile,
			conflictReason: infdReason,
			drift: func(obj client.Object) {
				obj.(*appsv1.Deployment).Spec.Template.Spec.Containers[0].Image = "drifted"
			},
		},
		"Service": {
			parentKind: "InferenceDeployment",
			proto:      func() client.Object { return &corev1.Service{} },
			foreign: func(owners []metav1.OwnerReference) client.Object {
				return &corev1.Service{
					Name: key.Name, Namespace: key.Namespace, UID: "foreign-child", Labels: foreignLabels, OwnerReferences: owners,
					Spec: corev1.ServiceSpec{
						Selector: foreignLabels,
						Ports:    []corev1.ServicePort{{Name: "other", Port: 9999, TargetPort: intstr.FromInt32(9999)}},
					},
				}
			},
			parent:         func() client.Object { return newParentInfD() },
			statusSubs:     []client.Object{&platformv1.InferenceDeployment{}},
			reconcile:      infdReconcile,
			conflictReason: infdReason,
			drift: func(obj client.Object) {
				obj.(*corev1.Service).Spec.Ports[0].Port = 1
			},
		},
		"plain Job": {
			parentKind: "MLTrainingJob",
			proto:      func() client.Object { return &batchv1.Job{} },
			foreign: func(owners []metav1.OwnerReference) client.Object {
				return &batchv1.Job{
					Name: key.Name, Namespace: key.Namespace, UID: "foreign-child", Labels: foreignLabels, OwnerReferences: owners,
					Spec: batchv1.JobSpec{
						Parallelism: new(int32(5)), Completions: new(int32(5)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{Labels: foreignLabels},
							Spec: corev1.PodSpec{
								RestartPolicy: corev1.RestartPolicyNever,
								Containers:    []corev1.Container{{Name: "x", Image: "busybox"}},
							},
						},
					},
				}
			},
			parent:         func() client.Object { return newParentMLTJ() },
			statusSubs:     []client.Object{&platformv1.MLTrainingJob{}},
			reconcile:      mltjReconcile,
			conflictReason: mltjReason,
			drift: func(obj client.Object) {
				obj.(*batchv1.Job).Spec.Parallelism = new(int32(3))
			},
		},
	}
	wantReason := map[string]string{
		"Deployment": infdReasonConflict,
		"Service":    infdReasonServiceConflict,
		"plain Job":  mltjReasonConflict,
	}

	newBase := func(tc childCase) client.WithWatch {
		return fake.NewClientBuilder().
			WithScheme(k8sClient.Scheme()).
			WithObjects(tc.parent()).
			WithStatusSubresource(tc.statusSubs...).
			WithIndex(&kueuev1beta1.Workload{}, WorkloadJobRefIndex, indexWorkloadByJobRef).
			WithGlobalResourceVersionCounter().
			Build()
	}
	// sameChild matches a write on the child; a read is matched on its key, because the object passed to Get may be empty.
	sameChild := func(tc childCase, obj client.Object) bool {
		return reflect.TypeOf(obj) == reflect.TypeOf(tc.proto()) && obj.GetName() == key.Name && obj.GetNamespace() == key.Namespace
	}
	sameRead := func(tc childCase, obj client.Object, k client.ObjectKey) bool {
		return reflect.TypeOf(obj) == reflect.TypeOf(tc.proto()) && k == key
	}
	// plant creates the foreign child through the unwrapped client and returns it as stored.
	plant := func(tc childCase, c client.WithWatch, owners []metav1.OwnerReference) client.Object {
		Expect(c.Create(ctx, tc.foreign(owners))).To(Succeed())
		stored := tc.proto()
		Expect(c.Get(ctx, key, stored)).To(Succeed())
		return stored
	}
	expectUntouched := func(tc childCase, c client.Client, planted client.Object) {
		Expect(planted).NotTo(BeNil(), "the race was never staged")
		got := tc.proto()
		Expect(c.Get(ctx, key, got)).To(Succeed())
		Expect(got.GetUID()).To(Equal(planted.GetUID()))
		Expect(got.GetLabels()).To(Equal(planted.GetLabels()))
		Expect(got.GetOwnerReferences()).To(Equal(planted.GetOwnerReferences()))
		Expect(equality.Semantic.DeepEqual(got, planted)).To(BeTrue(), "the foreign child was rewritten")
	}

	for _, name := range []string{"Deployment", "Service", "plain Job"} {
		tc := cases[name]

		Context(name, func() {
			for _, owner := range []string{"unowned", "previous parent"} {
				It("leaves an "+owner+" object that appears after the first read as it was", func() {
					var owners []metav1.OwnerReference
					if owner == "previous parent" {
						owners = previousParent(tc.parentKind)
					}
					base := newBase(tc)
					var planted client.Object
					gets := 0
					c := interceptor.NewClient(base, interceptor.Funcs{
						Get: func(ctx context.Context, w client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if sameRead(tc, obj, k) {
								gets++
								if gets == 2 && planted == nil {
									planted = plant(tc, w, owners)
								}
							}
							return w.Get(ctx, k, obj, opts...)
						},
					})
					_, err := tc.reconcile(c)
					Expect(err).NotTo(HaveOccurred())
					expectUntouched(tc, base, planted)
					Expect(tc.conflictReason(base)).To(Equal(wantReason[name]))
				})
			}

			It("re-reads after AlreadyExists on create and refuses the object that won", func() {
				base := newBase(tc)
				var planted client.Object
				var ops []string
				c := interceptor.NewClient(base, interceptor.Funcs{
					Get: func(ctx context.Context, w client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if sameRead(tc, obj, k) {
							ops = append(ops, "get")
						}
						return w.Get(ctx, k, obj, opts...)
					},
					Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if sameChild(tc, obj) {
							ops = append(ops, "create")
							if planted == nil {
								planted = plant(tc, w, nil)
							}
						}
						return w.Create(ctx, obj, opts...)
					},
				})
				_, err := tc.reconcile(c)
				Expect(err).NotTo(HaveOccurred())
				expectUntouched(tc, base, planted)
				Expect(tc.conflictReason(base)).To(Equal(wantReason[name]))
				Expect(ops).To(ContainElement("create"))
				Expect(ops[len(ops)-1]).To(Equal("get"), "the decision after AlreadyExists was not made on a fresh read: %v", ops)
			})

			It("re-reads after a conflict when its owned child is swapped before the update", func() {
				base := newBase(tc)
				_, err := tc.reconcile(base)
				Expect(err).NotTo(HaveOccurred())
				owned := tc.proto()
				Expect(base.Get(ctx, key, owned)).To(Succeed())
				Expect(metav1.IsControlledBy(owned, tc.parent())).To(BeTrue())
				tc.drift(owned)
				Expect(base.Update(ctx, owned)).To(Succeed())

				var planted client.Object
				var ops []string
				c := interceptor.NewClient(base, interceptor.Funcs{
					Get: func(ctx context.Context, w client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if sameRead(tc, obj, k) {
							ops = append(ops, "get")
						}
						return w.Get(ctx, k, obj, opts...)
					},
					Update: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if sameChild(tc, obj) {
							ops = append(ops, "update")
							if planted == nil {
								cur := tc.proto()
								Expect(w.Get(ctx, key, cur)).To(Succeed())
								Expect(w.Delete(ctx, cur)).To(Succeed())
								planted = plant(tc, w, nil)
							}
						}
						return w.Update(ctx, obj, opts...)
					},
				})
				_, err = tc.reconcile(c)
				Expect(err).NotTo(HaveOccurred())
				expectUntouched(tc, base, planted)
				Expect(tc.conflictReason(base)).To(Equal(wantReason[name]))
				Expect(ops).To(ContainElement("update"))
				Expect(ops[len(ops)-1]).To(Equal("get"), "the decision after the conflict was not made on a fresh read: %v", ops)
			})
		})
	}
})
