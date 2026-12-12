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
	"errors"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// fakeSignals answers every engine with one sample or one error, and records which Pods it was asked about.
type fakeSignals struct {
	mu     sync.Mutex
	sample EngineSample
	err    error
	read   []string
}

func (f *fakeSignals) Read(_ context.Context, pod *corev1.Pod, _ int32) (EngineSample, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.read = append(f.read, pod.Name)
	return f.sample, f.err
}

var _ = Describe("InferenceDeployment autoscaling", func() {
	ctx := context.Background()
	const ns = "autoscaling"

	BeforeEach(func() {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{Name: ns}))).To(Succeed())
	})
	AfterEach(func() {
		for _, obj := range []client.Object{&platformv1.InferenceDeployment{}, &appsv1.Deployment{}, &appsv1.ReplicaSet{}, &corev1.Service{}} {
			Expect(k8sClient.DeleteAllOf(ctx, obj, client.InNamespace(ns))).To(Succeed())
		}
		Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(ns), client.GracePeriodSeconds(0))).To(Succeed())
	})

	scaled := func(name string) *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: name, Namespace: ns,
			Spec: platformv1.InferenceDeploymentSpec{
				Model:       platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
				Image:       "stub:test",
				Replicas:    1,
				Autoscaling: &platformv1.InferenceAutoscaling{MaxReplicas: 4},
			},
		}
	}
	refused := func(obj *platformv1.InferenceDeployment, message string) {
		err := k8sClient.Create(ctx, obj)
		Expect(err).To(HaveOccurred(), "the apiserver accepted an object the rule exists to refuse")
		Expect(err.Error()).To(ContainSubstring(message))
	}

	It("fills the defaults the API promises", func() {
		Expect(k8sClient.Create(ctx, scaled("defaults"))).To(Succeed())
		got := &platformv1.InferenceDeployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "defaults"}, got)).To(Succeed())
		as := got.Spec.Autoscaling
		Expect(as.MinReplicas).To(Equal(int32(1)))
		Expect(as.TargetWaitingPerReplica).To(Equal(int32(2)))
		Expect(as.TargetKVCacheUsagePercent).To(Equal(int32(80)))
		Expect(as.ScaleUpCooldown.Duration).To(Equal(15 * time.Second))
		Expect(as.ScaleDownCooldown.Duration).To(Equal(5 * time.Minute))
		Expect(as.DrainSeconds).To(Equal(int32(60)))
	})

	It("refuses a second replica writer, single-engine features, and bounds that cannot hold", func() {
		o := scaled("external")
		o.Spec.ReplicasOwner = platformv1.ReplicasOwnerExternal
		refused(o, "autoscaling refuses replicasOwner External")

		o = scaled("affinity")
		o.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyPrefixAffinity}
		refused(o, "autoscaling refuses routing.policy PrefixAffinity")

		o = scaled("pending")
		o.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyPendingPrefill}
		refused(o, "autoscaling refuses routing.policy PendingPrefill")

		o = scaled("holdcap")
		o.Spec.Admission = &platformv1.InferenceAdmission{Mode: platformv1.AdmissionModeHoldCap, MaxHold: &metav1.Duration{Duration: 5 * time.Second}}
		refused(o, "autoscaling refuses admission.mode HoldCap")

		o = scaled("inverted")
		o.Spec.Autoscaling.MinReplicas = 5
		refused(o, "autoscaling.minReplicas must not exceed autoscaling.maxReplicas")

		o = scaled("long-drain")
		o.Spec.Autoscaling.DrainSeconds = 91
		refused(o, "drainSeconds")

		o = scaled("negative-cooldown")
		o.Spec.Autoscaling.ScaleDownCooldown = &metav1.Duration{Duration: -time.Second}
		refused(o, "scaleDownCooldown must lie between 0s and 1h")

		o = scaled("zero-floor")
		o.Spec.Autoscaling.MinReplicas = 0
		// Zero is the omitted value, so it is defaulted to 1 rather than refused.
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
	})

	Context("reconciling", func() {
		key := types.NamespacedName{Namespace: ns, Name: "served"}
		var clock time.Time
		var signals *fakeSignals
		var r *InferenceDeploymentReconciler

		BeforeEach(func() {
			clock = time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
			signals = &fakeSignals{sample: EngineSample{Waiting: 0, KVCacheUsage: 0.5}}
			r = &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Signals: signals, Now: func() time.Time { return clock }}
		})

		reconcileOnce := func() reconcile.Result {
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			return res
		}
		replicas := func() int32 {
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			return *dep.Spec.Replicas
		}
		// readyEngine creates what the absent Deployment and ReplicaSet controllers would: a ReplicaSet the Deployment controls and a ready Pod it controls.
		readyEngine := func(name string) {
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			rs := &appsv1.ReplicaSet{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "served-rs"}, rs); err != nil {
				rs = &appsv1.ReplicaSet{
					Name: "served-rs", Namespace: ns, Labels: dep.Spec.Template.Labels,
					Spec: appsv1.ReplicaSetSpec{Selector: dep.Spec.Selector, Template: dep.Spec.Template},
				}
				Expect(controllerutil.SetControllerReference(dep, rs, k8sClient.Scheme())).To(Succeed())
				Expect(k8sClient.Create(ctx, rs)).To(Succeed())
			}
			pod := &corev1.Pod{
				Name: name, Namespace: ns, Labels: dep.Spec.Template.Labels,
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "stub:test"}}},
			}
			Expect(controllerutil.SetControllerReference(rs, pod, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status.PodIP = "10.0.0.1"
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		}

		// Mutation that must turn this red: read a failed engine as zero load in decideReplicas.
		It("scales up on the queue, holds through a metrics outage, and reads only the Deployment's own engines", func() {
			Expect(k8sClient.Create(ctx, scaled("served"))).To(Succeed())
			res := reconcileOnce()
			Expect(replicas()).To(Equal(int32(1)))
			Expect(res.RequeueAfter).To(BeNumerically(">", 0), "an autoscaled deployment must be read again without an event")

			readyEngine("served-a")
			// A Pod that only carries the label, as any Pod in the namespace could, must not feed the decision.
			impostor := &corev1.Pod{
				Name: "impostor", Namespace: ns, Labels: map[string]string{instanceLabel: "served"},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "x", Image: "x"}}},
			}
			Expect(k8sClient.Create(ctx, impostor)).To(Succeed())
			impostor.Status.PodIP = "10.0.0.9"
			impostor.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, impostor)).To(Succeed())

			signals.sample = EngineSample{Waiting: 7, KVCacheUsage: 0.9}
			clock = clock.Add(autoscaleInterval)
			reconcileOnce()
			Expect(replicas()).To(Equal(int32(4)), "seven waiting on one engine against a target of two asks for four")
			Expect(signals.read).To(ConsistOf("served-a"))
			got := mustGet(ctx, key)
			Expect(got.Status.Autoscaling).NotTo(BeNil())
			Expect(got.Status.Autoscaling.WaitingRequests).To(Equal(int32(7)))
			Expect(got.Status.Autoscaling.LastScaleTime).NotTo(BeNil())
			cond := meta.FindStatusCondition(got.Status.Conditions, platformv1.ConditionScalingActive)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))

			// A reconcile before the interval reads nothing and changes nothing.
			signals.read = nil
			reconcileOnce()
			Expect(signals.read).To(BeEmpty())

			// The outage: every reading fails for twice the scale-down cooldown, and the replicas stay.
			signals.err = errors.New("dial tcp: connection refused")
			for range 2 * 300 / 5 {
				clock = clock.Add(autoscaleInterval)
				reconcileOnce()
			}
			Expect(replicas()).To(Equal(int32(4)))
			cond = meta.FindStatusCondition(mustGet(ctx, key).Status.Conditions, platformv1.ConditionScalingActive)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(reasonMetricsUnavailable))
		})

		// A server without an engine rolls with a surge, so removing autoscaling leaves the surge's shorter drain, not none.
		It("renders the drain on the serving Pods and returns to the surge drain without autoscaling", func() {
			Expect(k8sClient.Create(ctx, scaled("served"))).To(Succeed())
			reconcileOnce()
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			Expect(*dep.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(90)))
			Expect(dep.Spec.Template.Spec.Containers[0].Lifecycle.PreStop.Sleep.Seconds).To(Equal(int64(60)))

			infd := mustGet(ctx, key)
			infd.Spec.Autoscaling = nil
			Expect(k8sClient.Update(ctx, infd)).To(Succeed())
			res := reconcileOnce()
			Expect(res.RequeueAfter).To(BeZero())
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			Expect(dep.Spec.Template.Spec.Containers[0].Lifecycle.PreStop.Sleep.Seconds).To(Equal(int64(surgeDrainSeconds)))
			Expect(*dep.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(surgeDrainSeconds + drainShutdownSeconds)))
			Expect(meta.FindStatusCondition(mustGet(ctx, key).Status.Conditions, platformv1.ConditionScalingActive)).To(BeNil())
			Expect(mustGet(ctx, key).Status.Autoscaling).To(BeNil())
		})
	})
})
