package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// status.endpointSelection is read as the gateway's contract: once Delegated, requests go to the picker or nowhere.
var _ = Describe("the endpoint selection in force", func() {
	const ns = "delegated-force"
	var key types.NamespacedName
	n := 0
	BeforeEach(func() {
		n++
		if n == 1 {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: ns})).To(Succeed())
		}
		key = types.NamespacedName{Namespace: ns, Name: "chat" + strings.Repeat("x", n)}
		Expect(k8sClient.Create(ctx, delegatedInfD(ns, key.Name, delegatedMode))).To(Succeed())
	})
	reconcileWith := func(c client.Client) error {
		_, err := (&InferenceDeploymentReconciler{Client: c, Scheme: k8sClient.Scheme()}).Reconcile(ctx, reconcile.Request{NamespacedName: key})
		return err
	}
	inForce := func() string {
		GinkgoHelper()
		u := delegatedInfD(ns, key.Name, "")
		Expect(k8sClient.Get(ctx, key, u)).To(Succeed())
		got, _, err := unstructured.NestedString(u.Object, "status", "endpointSelection")
		Expect(err).NotTo(HaveOccurred())
		return got
	}
	pickerReplicas := func(ready int32) {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: key.Name + pickerSuffix}, dep)).To(Succeed())
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: ready, AvailableReplicas: ready, UnavailableReplicas: 1 - ready}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}
	setMode := func(selection any) {
		GinkgoHelper()
		body, err := json.Marshal(map[string]any{"spec": map[string]any{"endpointSelection": selection}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Patch(ctx, delegatedInfD(ns, key.Name, ""), client.RawPatch(types.MergePatchType, body))).To(Succeed())
	}

	It("waits for the first ready picker, and outlives that picker", func() {
		Expect(reconcileWith(k8sClient)).To(Succeed())
		Expect(inForce()).To(BeEmpty(), "requests would be refused while the first picker starts")
		pickerReplicas(1)
		Expect(reconcileWith(k8sClient)).To(Succeed())
		Expect(inForce()).To(Equal(delegatedMode))
		// Mutation that turns this red: derive the field from the picker's current readiness.
		pickerReplicas(0)
		Expect(reconcileWith(k8sClient)).To(Succeed())
		Expect(inForce()).To(Equal(delegatedMode), "a picker that failed must not hand its requests back to the Service")
	})

	// The gateway asks only behind this Service, so the UID has to follow the one the operator owns and no other.
	It("records the picker Service it owns, follows it when it is made again, and not to someone else's", func() {
		recorded := func() types.UID {
			GinkgoHelper()
			got := &platformv1.InferenceDeployment{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got.Status.EndpointPickerServiceUID
		}
		svcKey := types.NamespacedName{Namespace: ns, Name: key.Name + pickerSuffix}
		svc := &corev1.Service{}
		Expect(reconcileWith(k8sClient)).To(Succeed())
		Expect(k8sClient.Get(ctx, svcKey, svc)).To(Succeed())
		first := svc.UID
		Expect(recorded()).To(Equal(first))
		engines := func() types.UID {
			GinkgoHelper()
			got := &platformv1.InferenceDeployment{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got.Status.EngineServiceUID
		}
		// The serving Service is followed the same way, and also in the reconcile that makes it again.
		serving := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, serving)).To(Succeed())
		Expect(engines()).To(Equal(serving.UID))
		Expect(k8sClient.Delete(ctx, serving)).To(Succeed())
		Expect(reconcileWith(k8sClient)).To(Succeed())
		remade := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, remade)).To(Succeed())
		Expect(remade.UID).NotTo(Equal(serving.UID))
		Expect(engines()).To(Equal(remade.UID))
		remade.OwnerReferences = nil
		Expect(k8sClient.Update(ctx, remade)).To(Succeed())
		Expect(reconcileWith(k8sClient)).To(Succeed())
		Expect(engines()).To(BeEmpty(), "a serving Service that is not ours vouches for no engine")
		Expect(k8sClient.Delete(ctx, remade)).To(Succeed())

		Expect(k8sClient.Delete(ctx, svc)).To(Succeed())
		// Recorded with the Service itself: a later step that keeps failing must not leave the gateway refusing the right picker.
		Expect(k8sClient.Delete(ctx, &corev1.ServiceAccount{Name: svcKey.Name, Namespace: ns})).To(Succeed())
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		full := interceptor.NewClient(base, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.ServiceAccount); ok {
					return errors.New("exceeded quota")
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		Expect(reconcileWith(full)).To(Succeed())
		again := &corev1.Service{}
		Expect(k8sClient.Get(ctx, svcKey, again)).To(Succeed())
		Expect(again.UID).NotTo(Equal(first))
		Expect(recorded()).To(Equal(again.UID))

		Expect(k8sClient.Delete(ctx, again)).To(Succeed())
		foreign := &corev1.Service{Name: svcKey.Name, Namespace: ns, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 9002}}}}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		Expect(reconcileWith(k8sClient)).To(Succeed())
		Expect(recorded()).NotTo(Equal(foreign.UID))

		setMode(nil)
		Expect(reconcileWith(k8sClient)).To(Succeed())
		Expect(recorded()).To(BeEmpty())
		Expect(engines()).To(BeEmpty())
	})

	It("ends before the first delete when the mode is turned off", func() {
		Expect(reconcileWith(k8sClient)).To(Succeed())
		pickerReplicas(1)
		Expect(reconcileWith(k8sClient)).To(Succeed())
		Expect(inForce()).To(Equal(delegatedMode))
		setMode(nil)
		// The first delete fails, as an API server going away would make it, so what was recorded before it is what is left.
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		refused := errors.New("no deletes today")
		stuck := interceptor.NewClient(base, interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return refused },
		})
		Expect(reconcileWith(stuck)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, delegatedPool())).To(Succeed(), "nothing was deleted yet")
		Expect(inForce()).To(BeEmpty(), "turned on again, the gateway would ask a picker that is being removed")
	})

	// The gateway stops sending prompts to the picker on this reason and on no other.
	It("reports a picker Service lost to someone else even while the pool cannot be deleted", func() {
		Expect(reconcileWith(k8sClient)).To(Succeed())
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: key.Name + pickerSuffix}, svc)).To(Succeed())
		svc.OwnerReferences = nil
		Expect(k8sClient.Update(ctx, svc)).To(Succeed())
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		stuck := interceptor.NewClient(base, interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return errors.New("no deletes today")
			},
		})
		Expect(reconcileWith(stuck)).To(Succeed())
		got := &platformv1.InferenceDeployment{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		c := meta.FindStatusCondition(got.Status.Conditions, platformv1.ConditionDelegatedRoutingReady)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal(platformv1.ReasonDelegatedRoutingConflict))
		Expect(c.Message).To(ContainSubstring("no deletes today"))
	})

	It("narrows the serving Service to the pool's Pods while the mode is on, and only then", func() {
		Expect(reconcileWith(k8sClient)).To(Succeed())
		pool := delegatedPool()
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		want, _, _ := unstructured.NestedStringMap(pool.Object, "spec", "selector", "matchLabels")
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.Selector).To(Equal(want), "a Pod outside the pool would pass for one of its endpoints")
		setMode(nil)
		Expect(reconcileWith(k8sClient)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.Selector).To(Equal(map[string]string{"app.kubernetes.io/instance": key.Name}))
	})
})
