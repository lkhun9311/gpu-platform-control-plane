package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The names below are written out rather than taken from the controller, so these specs compile on a tree without the mode and fail there on what is missing from the cluster.
const (
	delegatedMode      = "Delegated"
	delegatedCondition = "DelegatedRoutingReady"
	pickerSuffix       = "-epp"
)

// delegatedPool is an empty InferencePool to read into.
func delegatedPool() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "inference.networking.k8s.io", Version: "v1", Kind: "InferencePool"})
	return u
}

// delegatedInfD is an unstructured InferenceDeployment, so spec.endpointSelection can be written before the Go type has it.
func delegatedInfD(ns, name, selection string) *unstructured.Unstructured {
	spec := map[string]any{
		"model": map[string]any{"name": "stub-v1", "storageUri": "stub://profile?tokens=4"},
		"image": "benchharness:delegated", "gpuCount": int64(0), "replicas": int64(1), "port": int64(8090),
	}
	if selection != "" {
		spec["endpointSelection"] = selection
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(platformv1.GroupVersion.WithKind("InferenceDeployment"))
	u.SetNamespace(ns)
	u.SetName(name)
	return u
}

// selectsLabels is what a pool's matchLabels does: every pair must match.
func selectsLabels(selector, labels map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

var _ = Describe("delegated routing", func() {
	ctx := context.Background()
	var nsSeq atomic.Int32

	newNS := func() string {
		GinkgoHelper()
		name := fmt.Sprintf("delegated-%d", nsSeq.Add(1))
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: name})).To(Succeed())
		return name
	}
	reconcileOnce := func(key types.NamespacedName) reconcile.Result {
		GinkgoHelper()
		r := &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	setMode := func(key types.NamespacedName, selection any) {
		GinkgoHelper()
		body, err := json.Marshal(map[string]any{"spec": map[string]any{"endpointSelection": selection}})
		Expect(err).NotTo(HaveOccurred())
		u := delegatedInfD(key.Namespace, key.Name, "")
		Expect(k8sClient.Patch(ctx, u, client.RawPatch(types.MergePatchType, body))).To(Succeed())
	}
	// mustCreate creates the deployment and reconciles it once.
	mustCreate := func(ns, name, selection string) types.NamespacedName {
		GinkgoHelper()
		u := delegatedInfD(ns, name, selection)
		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		key := client.ObjectKeyFromObject(u)
		reconcileOnce(key)
		return key
	}
	pickerKey := func(key types.NamespacedName) types.NamespacedName {
		return types.NamespacedName{Namespace: key.Namespace, Name: key.Name + pickerSuffix}
	}
	// children are the five objects the mode renders, each with the key it lives at.
	children := func(key types.NamespacedName) map[string]struct {
		key types.NamespacedName
		obj client.Object
	} {
		type child = struct {
			key types.NamespacedName
			obj client.Object
		}
		p := pickerKey(key)
		return map[string]child{
			"InferencePool":  {key, delegatedPool()},
			"Deployment":     {p, &appsv1.Deployment{}},
			"Service":        {p, &corev1.Service{}},
			"ServiceAccount": {p, &corev1.ServiceAccount{}},
			"RoleBinding":    {p, &rbacv1.RoleBinding{}},
		}
	}
	// present lists the children that exist, so a failure names them.
	present := func(key types.NamespacedName) []string {
		GinkgoHelper()
		var got []string
		for kind, c := range children(key) {
			err := k8sClient.Get(ctx, c.key, c.obj)
			if err == nil {
				got = append(got, kind)
				continue
			}
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "read %s: %v", kind, err)
		}
		slices.Sort(got)
		return got
	}
	allChildren := []string{"Deployment", "InferencePool", "RoleBinding", "Service", "ServiceAccount"}
	condition := func(key types.NamespacedName) *metav1.Condition {
		GinkgoHelper()
		got := &platformv1.InferenceDeployment{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return meta.FindStatusCondition(got.Status.Conditions, delegatedCondition)
	}
	poolSelector := func(key types.NamespacedName) map[string]string {
		GinkgoHelper()
		pool := delegatedPool()
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed(), "the InferencePool of %s", key)
		sel, _, err := unstructured.NestedStringMap(pool.Object, "spec", "selector", "matchLabels")
		Expect(err).NotTo(HaveOccurred())
		return sel
	}

	It("renders the pool, and a picker configured for that pool, all owned by the deployment", func() {
		key := mustCreate(newNS(), "chat", delegatedMode)
		Expect(present(key)).To(Equal(allChildren))

		infd := &platformv1.InferenceDeployment{}
		Expect(k8sClient.Get(ctx, key, infd)).To(Succeed())
		for kind, c := range children(key) {
			Expect(k8sClient.Get(ctx, c.key, c.obj)).To(Succeed())
			// envtest runs no garbage collector, so the reference that makes it collect the child is what is checked here.
			ref := metav1.GetControllerOf(c.obj)
			Expect(ref).NotTo(BeNil(), "%s has no controller", kind)
			Expect(ref.UID).To(Equal(infd.UID), kind)
			Expect(ptr.Deref(ref.BlockOwnerDeletion, false)).To(BeTrue(), kind)
		}

		pool := delegatedPool()
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		ref, _, _ := unstructured.NestedMap(pool.Object, "spec", "endpointPickerRef")
		Expect(ref).To(HaveKeyWithValue("name", "chat-epp"))
		Expect(ref).To(HaveKeyWithValue("kind", "Service"))
		Expect(ref).To(HaveKeyWithValue("failureMode", "FailClose"))
		Expect(ref).To(HaveKeyWithValue("port", map[string]any{"number": int64(9002)}))
		ports, _, _ := unstructured.NestedSlice(pool.Object, "spec", "targetPorts")
		Expect(ports).To(Equal([]any{map[string]any{"number": int64(8090)}}))

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, pickerKey(key), dep)).To(Succeed())
		pod := dep.Spec.Template.Spec
		args := pod.Containers[0].Args
		Expect(args).To(ContainElements("--pool-name=chat", "--pool-namespace="+key.Namespace, "--pool-group=inference.networking.k8s.io"))
		Expect(pod.Containers[0].Image).To(ContainSubstring("@sha256:"), "the picker runs by digest")
		Expect(pod.ServiceAccountName).To(Equal("chat-epp"))

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, pickerKey(key), svc)).To(Succeed())
		Expect(selectsLabels(svc.Spec.Selector, dep.Spec.Template.Labels)).To(BeTrue(), "the picker Service selects the picker's Pods")
		Expect(svc.Spec.Ports).To(HaveLen(1))
		Expect(svc.Spec.Ports[0].Port).To(Equal(int32(9002)))

		rb := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, pickerKey(key), rb)).To(Succeed())
		Expect(rb.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "gpu-platform-control-plane-endpoint-picker"}))
		Expect(rb.Subjects).To(Equal([]rbacv1.Subject{{Kind: "ServiceAccount", Name: "chat-epp", Namespace: key.Namespace}}))
	})

	// Mutation named in #969: omit the pool's instance label, and "another deployment of the namespace" is selected.
	It("selects exactly the deployment's serving Pods and nobody else's", func() {
		ns, otherNS := newNS(), newNS()
		key := mustCreate(ns, "chat", delegatedMode)
		neighbour := mustCreate(ns, "chat2", "")
		foreign := mustCreate(otherNS, "chat", delegatedMode)
		sel := poolSelector(key)

		podLabels := func(k types.NamespacedName) map[string]string {
			GinkgoHelper()
			d := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, k, d)).To(Succeed())
			return d.Spec.Template.Labels
		}
		// Real Pods, listed the way the picker lists them: by the pool's labels, in the pool's namespace.
		mkPod := func(ns, name string, labels map[string]string) {
			GinkgoHelper()
			Expect(k8sClient.Create(ctx, &corev1.Pod{
				Namespace: ns, Name: name, Labels: labels,
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
			})).To(Succeed())
		}
		mkPod(ns, "engine-0", podLabels(key))
		mkPod(ns, "engine-1", podLabels(key))
		mkPod(ns, "neighbour", podLabels(neighbour))
		mkPod(ns, "picker", podLabels(pickerKey(key)))
		// A Helm chart whose release is also called chat sets the instance label too.
		mkPod(ns, "helm-release", map[string]string{"app.kubernetes.io/instance": "chat"})
		mkPod(otherNS, "other-tenant", podLabels(foreign))

		var pods corev1.PodList
		Expect(k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels(sel))).To(Succeed())
		var names []string
		for i := range pods.Items {
			names = append(names, pods.Items[i].Name)
		}
		Expect(names).To(ConsistOf("engine-0", "engine-1"))
		// The namespace is what keeps the other tenant out today; the labels differ as well, so one defence failing is not enough.
		Expect(selectsLabels(sel, podLabels(foreign))).To(BeFalse(), "the selector matches another tenant's Pods by label")

		// The serving Service selects by the instance label alone, so the picker must not carry the deployment's.
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(selectsLabels(svc.Spec.Selector, podLabels(pickerKey(key)))).To(BeFalse(), "the serving Service selects the picker")
	})

	It("removes all five when the mode is turned off, and leaves the serving objects as they were", func() {
		key := mustCreate(newNS(), "chat", delegatedMode)
		Expect(present(key)).To(Equal(allChildren))
		before := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, before)).To(Succeed())

		setMode(key, nil)
		reconcileOnce(key)
		Expect(present(key)).To(BeEmpty())
		Expect(condition(key)).To(BeNil())
		after := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, after)).To(Succeed())
		Expect(after.Generation).To(Equal(before.Generation), "turning the mode off must not roll the engines")
		Expect(k8sClient.Get(ctx, key, &corev1.Service{})).To(Succeed())
	})

	It("removes them when the serving half is refused", func() {
		key := mustCreate(newNS(), "chat", delegatedMode)
		Expect(present(key)).To(Equal(allChildren))
		// A foreign Deployment under the serving name makes the serving reconcile stop at DeploymentConflict.
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		dep.OwnerReferences = nil
		Expect(k8sClient.Update(ctx, dep)).To(Succeed())
		setMode(key, "Service")
		reconcileOnce(key)
		Expect(present(key)).To(BeEmpty())
	})

	It("keeps the picker until a pool held by a finalizer is gone", func() {
		key := mustCreate(newNS(), "chat", delegatedMode)
		pool := delegatedPool()
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		pool.SetFinalizers([]string{"example.com/hold"})
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		setMode(key, nil)
		res := reconcileOnce(key)
		Expect(present(key)).To(Equal(allChildren), "a pool still being served from needs its picker")
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(condition(key)).NotTo(BeNil(), "the condition is what makes an interrupted removal resume")

		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		pool.SetFinalizers(nil)
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		reconcileOnce(key)
		Expect(present(key)).To(BeEmpty())
		Expect(condition(key)).To(BeNil())
	})

	It("does not call a terminating pool ready when the mode comes back on", func() {
		key := mustCreate(newNS(), "chat", delegatedMode)
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, pickerKey(key), dep)).To(Succeed())
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		pool := delegatedPool()
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		held := pool.GetUID()
		pool.SetFinalizers([]string{"example.com/hold"})
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		setMode(key, nil)
		reconcileOnce(key)
		setMode(key, delegatedMode)
		Expect(reconcileOnce(key).RequeueAfter).To(BeNumerically("<=", 10*time.Second), "the pool goes when its finalizer does, and nothing watches it")
		c := condition(key)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse), "the pool is scheduled for deletion whatever the picker says")

		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		pool.SetFinalizers(nil)
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		reconcileOnce(key)
		Expect(condition(key).Status).To(Equal(metav1.ConditionTrue))
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		Expect(pool.GetUID()).NotTo(Equal(held))
	})

	It("writes nothing for a deployment without the mode", func() {
		for _, selection := range []string{"", "Service"} {
			key := mustCreate(newNS(), "chat", selection)
			Expect(present(key)).To(BeEmpty())
			Expect(condition(key)).To(BeNil())
		}
	})

	It("reports the picker's readiness apart from the engines'", func() {
		key := mustCreate(newNS(), "chat", delegatedMode)
		c := condition(key)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("PickerNotReady"))

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, pickerKey(key), dep)).To(Succeed())
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		reconcileOnce(key)
		c = condition(key)
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal("PickerReady"))
		infd := &platformv1.InferenceDeployment{}
		Expect(k8sClient.Get(ctx, key, infd)).To(Succeed())
		Expect(c.ObservedGeneration).To(Equal(infd.Generation))
		avail := meta.FindStatusCondition(infd.Status.Conditions, "Available")
		Expect(avail).NotTo(BeNil())
		Expect(avail.Status).To(Equal(metav1.ConditionFalse), "no engine is ready, whatever the picker says")
	})

	It("repairs a pool somebody edited, and writes nothing when nothing changed", func() {
		key := mustCreate(newNS(), "chat", delegatedMode)
		want := poolSelector(key)
		pool := delegatedPool()
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		Expect(unstructured.SetNestedStringMap(pool.Object, map[string]string{"app.kubernetes.io/name": "inferencedeployment"}, "spec", "selector", "matchLabels")).To(Succeed())
		Expect(unstructured.SetNestedField(pool.Object, "FailOpen", "spec", "endpointPickerRef", "failureMode")).To(Succeed())
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		Expect(reconcileOnce(key).RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", time.Minute)),
			"nothing watches the pool, so the next look has to be scheduled")
		Expect(poolSelector(key)).To(Equal(want))
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		mode, _, _ := unstructured.NestedString(pool.Object, "spec", "endpointPickerRef", "failureMode")
		Expect(mode).To(Equal("FailClose"))

		versions := func() map[string]string {
			GinkgoHelper()
			got := map[string]string{}
			for kind, c := range children(key) {
				Expect(k8sClient.Get(ctx, c.key, c.obj)).To(Succeed())
				got[kind] = c.obj.GetResourceVersion()
			}
			return got
		}
		settled := versions()
		// The API server drops an update that changes nothing, so the requests are counted as well as their effect.
		var sent []string
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		counting := interceptor.NewClient(base, interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if strings.HasSuffix(obj.GetName(), pickerSuffix) || obj.GetObjectKind().GroupVersionKind().Kind == "InferencePool" {
					sent = append(sent, fmt.Sprintf("%T %s", obj, obj.GetName()))
				}
				return c.Update(ctx, obj, opts...)
			},
		})
		_, err = (&InferenceDeploymentReconciler{Client: counting, Scheme: k8sClient.Scheme()}).Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(sent).To(BeEmpty(), "a settled deployment is looked at every minute")
		Expect(versions()).To(Equal(settled))
	})

	It("refuses a picker Service it does not own, and takes its pool away", func() {
		key := mustCreate(newNS(), "chat", delegatedMode)
		Expect(present(key)).To(Equal(allChildren))
		// Whoever holds this Service answers for the pool, so a pool pointing at a foreign one is worse than none.
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, pickerKey(key), svc)).To(Succeed())
		svc.OwnerReferences = nil
		Expect(k8sClient.Update(ctx, svc)).To(Succeed())
		reconcileOnce(key)
		c := condition(key)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal("DelegatedRoutingConflict"))
		Expect(c.Message).To(ContainSubstring("Service chat-epp"))
		Expect(present(key)).NotTo(ContainElement("InferencePool"))

		// Turning the mode off removes only what is ours.
		setMode(key, nil)
		reconcileOnce(key)
		Expect(present(key)).To(Equal([]string{"Service"}))
	})

	It("never adopts a pool of the same name", func() {
		ns := newNS()
		foreign := delegatedPool()
		foreign.SetNamespace(ns)
		foreign.SetName("chat")
		foreign.Object["spec"] = map[string]any{
			"selector":          map[string]any{"matchLabels": map[string]any{"app": "theirs"}},
			"targetPorts":       []any{map[string]any{"number": int64(1234)}},
			"endpointPickerRef": map[string]any{"name": "theirs", "port": map[string]any{"number": int64(9002)}},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		key := mustCreate(ns, "chat", delegatedMode)
		c := condition(key)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal("DelegatedRoutingConflict"))
		Expect(c.Message).To(ContainSubstring("InferencePool chat"))
		Expect(poolSelector(key)).To(Equal(map[string]string{"app": "theirs"}))
		Expect(k8sClient.Get(ctx, key, &appsv1.Deployment{})).To(Succeed(), "serving is not held up by a pool conflict")
	})

	DescribeTable("the CRD refuses what the mode cannot serve", func(edit func(u *unstructured.Unstructured), want string) {
		u := delegatedInfD(newNS(), "chat", delegatedMode)
		edit(u)
		err := k8sClient.Create(ctx, u)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(want))
	},
		Entry("an unknown mode", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "Sometimes", "spec", "endpointSelection")
		}, "spec.endpointSelection"),
		Entry("the KServe backend", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "KServe", "spec", "backend")
		}, "endpointSelection Delegated refuses backend KServe"),
		Entry("HoldCap", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedMap(u.Object, map[string]any{"mode": "HoldCap", "maxHold": "5s"}, "spec", "admission")
		}, "endpointSelection Delegated refuses admission.mode HoldCap"),
		Entry("a name whose picker name would not fit", func(u *unstructured.Unstructured) {
			u.SetName(strings.Repeat("a", 60))
		}, "at most 59 characters"),
	)

	It("refuses a port change while the mode stays on, and allows it with the mode off", func() {
		key := mustCreate(newNS(), "chat", delegatedMode)
		port := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"port":8091}}`))
		err := k8sClient.Patch(ctx, delegatedInfD(key.Namespace, key.Name, ""), port)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.port cannot change while endpointSelection is Delegated"))
		setMode(key, nil)
		Expect(k8sClient.Patch(ctx, delegatedInfD(key.Namespace, key.Name, ""), port)).To(Succeed())
	})

	// A real manager against an API server that never heard of InferencePool: the suite's own has the CRD, so this spec starts another.
	It("reports a missing InferencePool CRD, serves everyone meanwhile, and recovers when it is installed", func() {
		env := &envtest.Environment{
			CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
			ErrorIfCRDPathMissing: true,
			BinaryAssetsDirectory: testEnv.BinaryAssetsDirectory,
		}
		cfg, err := env.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(env.Stop()).To(Succeed()) })
		sch := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(sch)).To(Succeed())
		Expect(platformv1.AddToScheme(sch)).To(Succeed())
		Expect(apiextensionsv1.AddToScheme(sch)).To(Succeed())
		c, err := client.New(cfg, client.Options{Scheme: sch})
		Expect(err).NotTo(HaveOccurred())

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme: sch, Metrics: metricsserver.Options{BindAddress: "0"},
			Controller: config.Controller{SkipNameValidation: new(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&InferenceDeploymentReconciler{Client: mgr.GetClient(), Scheme: sch, APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr)).To(Succeed())
		mctx, stop := context.WithCancel(ctx)
		exited := make(chan error, 1)
		go func() { exited <- mgr.Start(mctx) }()
		DeferCleanup(func() {
			stop()
			Eventually(exited, 30*time.Second).Should(Receive(BeNil()))
		})

		// The delegated one goes first, so a manager it stopped would never serve the plain one.
		key := types.NamespacedName{Namespace: "default", Name: "chat"}
		Expect(c.Create(ctx, delegatedInfD(key.Namespace, key.Name, delegatedMode))).To(Succeed())
		cond := func(g Gomega) *metav1.Condition {
			got := &platformv1.InferenceDeployment{}
			g.Expect(c.Get(ctx, key, got)).To(Succeed())
			found := meta.FindStatusCondition(got.Status.Conditions, delegatedCondition)
			g.Expect(found).NotTo(BeNil(), "no %s condition", delegatedCondition)
			return found
		}
		Eventually(func(g Gomega) {
			got := cond(g)
			g.Expect(got.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(got.Reason).To(Equal("InferencePoolCRDMissing"))
		}, 20*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(c.Create(ctx, delegatedInfD("default", "plain", ""))).To(Succeed())
		for _, name := range []string{"chat", "plain"} {
			Eventually(func() error {
				return c.Get(ctx, types.NamespacedName{Namespace: "default", Name: name}, &appsv1.Deployment{})
			}, 20*time.Second, 100*time.Millisecond).Should(Succeed(), name)
		}
		Expect(apierrors.IsNotFound(c.Get(ctx, pickerKey(key), &appsv1.Deployment{}))).To(BeTrue(), "a picker without its CRD could only restart")
		Consistently(exited, time.Second).ShouldNot(Receive())

		raw, err := os.ReadFile(filepath.Join("..", "..", "config", "inference-extension-crds", "inferencepools.yaml"))
		Expect(err).NotTo(HaveOccurred())
		crd := &apiextensionsv1.CustomResourceDefinition{}
		Expect(yaml.Unmarshal(raw, crd)).To(Succeed())
		Expect(c.Create(ctx, crd)).To(Succeed())
		// An edit stands in for the one-minute retry, which is too long to wait for here.
		n := 0
		Eventually(func(g Gomega) {
			n++
			u := delegatedInfD(key.Namespace, key.Name, "")
			g.Expect(c.Patch(ctx, u, client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"metadata":{"annotations":{"poke":"%d"}}}`, n)))).To(Succeed())
			g.Expect(cond(g).Reason).To(Equal("PickerNotReady"))
			g.Expect(c.Get(ctx, key, delegatedPool())).To(Succeed())
		}, 30*time.Second, 500*time.Millisecond).Should(Succeed())
	})
})
