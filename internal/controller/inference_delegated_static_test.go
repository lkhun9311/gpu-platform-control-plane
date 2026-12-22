package controller

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

func delegatedFixture() *platformv1.InferenceDeployment {
	return &platformv1.InferenceDeployment{
		Name: "chat", Namespace: "tenant-a",
		Spec: platformv1.InferenceDeploymentSpec{Port: 8090, EndpointSelection: platformv1.EndpointSelectionDelegated},
	}
}

func readRole(t *testing.T, path string) *rbacv1.ClusterRole {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	role := &rbacv1.ClusterRole{}
	if err := yaml.Unmarshal(raw, role); err != nil {
		t.Fatal(err)
	}
	return role
}

// The picker's arguments are rendered for one llm-d release, so the default image and the pin the experiments use must be the same one.
func TestTheDefaultPickerIsTheReleaseTheRepositoryPins(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "hack", "gie-epp", "versions.env"))
	if err != nil {
		t.Fatal(err)
	}
	pins := map[string]string{}
	for line := range strings.Lines(string(raw)) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			pins[k] = strings.Trim(v, `"`)
		}
	}
	if want := pins["EPP_IMAGE_REPO"] + "@" + pins["EPP_IMAGE_DIGEST"]; DefaultEndpointPickerImage != want {
		t.Fatalf("DefaultEndpointPickerImage is %s, and versions.env pins %s", DefaultEndpointPickerImage, want)
	}
}

func TestThePickerImageOverrideReplacesOnlyTheImage(t *testing.T) {
	var def, mirror appsv1.Deployment
	mutatePickerDeployment(delegatedFixture(), &def, DefaultEndpointPickerImage)
	mutatePickerDeployment(delegatedFixture(), &mirror, "mirror.example/epp@sha256:0")
	if got := mirror.Spec.Template.Spec.Containers[0].Image; got != "mirror.example/epp@sha256:0" {
		t.Fatalf("the override rendered image %s", got)
	}
	mirror.Spec.Template.Spec.Containers[0].Image = DefaultEndpointPickerImage
	if !equality.Semantic.DeepEqual(def, mirror) {
		t.Fatal("the override changed more than the image")
	}
}

// One picker with FailClose means a gap between two pickers is an outage.
func TestAPickerIsReplacedWithoutAGap(t *testing.T) {
	var d appsv1.Deployment
	mutatePickerDeployment(delegatedFixture(), &d, "i")
	ru := d.Spec.Strategy.RollingUpdate
	if d.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType || ru == nil || ru.MaxUnavailable.IntValue() != 0 || ru.MaxSurge.IntValue() != 1 {
		t.Fatalf("strategy %+v lets the old picker stop before the new one is ready", d.Spec.Strategy)
	}
	pod := d.Spec.Template.Spec
	// 5 s before SIGTERM and the picker's own 30 s drain have to fit, or streams through it are cut.
	if grace, preStop := *pod.TerminationGracePeriodSeconds, pod.Containers[0].Lifecycle.PreStop.Sleep.Seconds; grace <= preStop+30 {
		t.Fatalf("a grace period of %d s cuts the 30 s drain after a %d s pre-stop", grace, preStop)
	}
}

func TestPickerStateReadsTheDeployment(t *testing.T) {
	for name, tc := range map[string]struct {
		st     appsv1.DeploymentStatus
		status metav1.ConditionStatus
		reason string
	}{
		"nothing yet":                 {appsv1.DeploymentStatus{}, metav1.ConditionFalse, reasonPickerNotReady},
		"available":                   {appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}, metav1.ConditionTrue, reasonPickerReady},
		"new one starting":            {appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1, UnavailableReplicas: 1}, metav1.ConditionTrue, reasonPickerRollingOut},
		"change not yet observed":     {appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}, metav1.ConditionTrue, reasonPickerRollingOut},
		"the only one is unavailable": {appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, UnavailableReplicas: 1}, metav1.ConditionFalse, reasonPickerNotReady},
	} {
		status, reason, _ := pickerState(&appsv1.Deployment{Name: "chat-epp", Generation: 2, Status: tc.st})
		if status != tc.status || reason != tc.reason {
			t.Errorf("%s: got %s/%s, want %s/%s", name, status, reason, tc.status, tc.reason)
		}
	}
}

// A server older than GIE v1.6 prunes appProtocol, so writing it there would differ from the stored copy on every look.
func TestAppProtocolIsWrittenOnlyWhereTheServerStoresIt(t *testing.T) {
	old, stored := newInferencePool(), newInferencePool()
	_ = unstructured.SetNestedField(stored.Object, "kubernetes.io/h2c", "spec", "appProtocol")
	mutateInferencePool(delegatedFixture(), old)
	mutateInferencePool(delegatedFixture(), stored)
	if v, ok, _ := unstructured.NestedString(old.Object, "spec", "appProtocol"); ok {
		t.Errorf("appProtocol %q was written to a server that stores none", v)
	}
	if v, _, _ := unstructured.NestedString(stored.Object, "spec", "appProtocol"); v != "http" {
		t.Errorf("a stored appProtocol was left at %q", v)
	}
}

// The manager binds one role by name and may not widen it, and it holds no list or watch it does not use.
func TestDelegatedRoutingGrantsTheManagerNoMoreThanItUses(t *testing.T) {
	role := readRole(t, filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	want := []string{"create", "delete", "get", "update"}
	seen := map[string]bool{}
	for _, r := range role.Rules {
		if slices.Contains(r.Verbs, "escalate") || slices.Contains(r.Verbs, "impersonate") {
			t.Errorf("the manager may %v on %v", r.Verbs, r.Resources)
		}
		if slices.Contains(r.APIGroups, rbacv1.GroupName) && slices.Contains(r.Resources, "clusterroles") {
			seen["bind"] = true
			if !slices.Equal(r.Verbs, []string{"bind"}) || !slices.Equal(r.ResourceNames, []string{endpointPickerClusterRole}) {
				t.Errorf("the manager's right over ClusterRoles is %v on %v, not bind on %s alone", r.Verbs, r.ResourceNames, endpointPickerClusterRole)
			}
		}
		for _, res := range []string{"inferencepools", "serviceaccounts", "rolebindings", "roles"} {
			if !slices.Contains(r.Resources, res) {
				continue
			}
			seen[res] = true
			if res == "roles" || !slices.Equal(r.Verbs, want) {
				t.Errorf("the manager may %v on %s, and uses %v", r.Verbs, res, want)
			}
		}
	}
	for _, res := range []string{"bind", "inferencepools", "serviceaccounts", "rolebindings"} {
		if !seen[res] {
			t.Errorf("the manager's role grants nothing for %s", res)
		}
	}
}

// A RoleBinding to a name no overlay installs is accepted by the API server and grants nothing, so the picker would wait forever.
func TestEveryOverlayInstallsThePickerRoleUnderTheNameTheManagerBinds(t *testing.T) {
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is not on PATH, so the overlays cannot be rendered here")
	}
	for _, overlay := range []string{"operator", "operator-webhook", "default", "default-no-webhook"} {
		out, err := exec.Command("kubectl", "kustomize", filepath.Join("..", "..", "config", overlay)).Output()
		if err != nil {
			t.Fatalf("render %s: %v", overlay, err)
		}
		found := false
		for doc := range strings.SplitSeq(string(out), "\n---\n") {
			role := &rbacv1.ClusterRole{}
			if yaml.Unmarshal([]byte(doc), role) != nil || role.Kind != "ClusterRole" || role.Name != endpointPickerClusterRole {
				continue
			}
			found = true
			for _, r := range role.Rules {
				if !slices.Equal(r.Verbs, []string{"get", "list", "watch"}) {
					t.Errorf("%s: a picker may %v on %v", overlay, r.Verbs, r.Resources)
				}
			}
		}
		if !found {
			t.Errorf("config/%s installs no ClusterRole %s", overlay, endpointPickerClusterRole)
		}
	}
}

// In a tenant's default-deny namespace the picker reaches what it needs, and the tenant's own Pods do not reach the picker.
func TestTheTenantBundleLetsThePickerWorkAndKeepsTheTenantOut(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "tenants", "serve-a", "bundle.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	policies := map[string]*networkingv1.NetworkPolicy{}
	for doc := range strings.SplitSeq(string(raw), "\n---\n") {
		np := &networkingv1.NetworkPolicy{}
		if yaml.Unmarshal([]byte(doc), np) == nil && np.Kind == "NetworkPolicy" {
			policies[np.Name] = np
		}
	}
	matches := func(sel *metav1.LabelSelector, set map[string]string) bool {
		s, err := metav1.LabelSelectorAsSelector(sel)
		if err != nil {
			t.Fatal(err)
		}
		return s.Matches(labels.Set(set))
	}
	picker, engine := pickerLabels(delegatedFixture()), infdLabels(delegatedFixture())
	trainer := map[string]string{"app.kubernetes.io/name": "mltrainingjob"}

	same := policies["allow-same-namespace"]
	if same == nil {
		t.Fatal("the bundle has no allow-same-namespace policy")
	}
	if !matches(&same.Spec.PodSelector, trainer) {
		t.Fatal("the trainer fixture is not governed by allow-same-namespace, so this test proves nothing")
	}
	if matches(&same.Spec.PodSelector, picker) || matches(same.Spec.Ingress[0].From[0].PodSelector, picker) || matches(same.Spec.Egress[0].To[0].PodSelector, picker) {
		t.Error("allow-same-namespace covers the picker, so a tenant's trainer can query it")
	}
	for name, tc := range map[string]struct{ to, from map[string]string }{
		"allow-picker-to-engines":  {engine, picker},
		"allow-gateway-to-pickers": {picker, map[string]string{"app.kubernetes.io/component": "gateway"}},
	} {
		np := policies[name]
		if np == nil || !matches(&np.Spec.PodSelector, tc.to) || !matches(np.Spec.Ingress[0].From[0].PodSelector, tc.from) {
			t.Errorf("%s does not let %v reach %v", name, tc.from, tc.to)
		}
	}
	if np := policies["allow-picker-egress"]; np == nil || !matches(&np.Spec.PodSelector, picker) || !matches(np.Spec.Egress[0].To[0].PodSelector, engine) {
		t.Error("allow-picker-egress does not let the picker reach the engines")
	}
}

var _ = Describe("the endpoint picker image override", func() {
	It("gives a picker a log level only when asked", func() {
		const ns = "delegated-verbosity"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: ns})).To(Succeed())
		infd := delegatedInfD(ns, "chat", delegatedMode)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		for _, v := range []int{0, 3, 0} {
			r := &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), EndpointPickerVerbosity: v}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(infd)})
			Expect(err).NotTo(HaveOccurred())
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "chat-epp"}, dep)).To(Succeed())
			Expect(slices.Contains(dep.Spec.Template.Spec.Containers[0].Args, "--v=3")).To(Equal(v == 3))
		}
	})

	It("reaches a running picker, and going back restores the default", func() {
		const ns = "delegated-image"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: ns})).To(Succeed())
		infd := delegatedInfD(ns, "chat", delegatedMode)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		for _, tc := range []struct{ override, want string }{
			{"", DefaultEndpointPickerImage}, {"mirror.example/epp@sha256:0", "mirror.example/epp@sha256:0"}, {"", DefaultEndpointPickerImage},
		} {
			r := &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), EndpointPickerImage: tc.override}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(infd)})
			Expect(err).NotTo(HaveOccurred())
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "chat-epp"}, dep)).To(Succeed())
			Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal(tc.want))
		}
	})
})

var _ = Describe("a picker Service lost to someone else", func() {
	// Mutation that turns this red: sync the ServiceAccount before the Service.
	It("takes the pool away even while the picker's identity cannot be written", func() {
		const ns = "delegated-lost-service"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: ns})).To(Succeed())
		infd := delegatedInfD(ns, "chat", delegatedMode)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(infd)}
		_, err := (&InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}).Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, delegatedPool())).To(Succeed())

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "chat-epp"}, svc)).To(Succeed())
		svc.OwnerReferences = nil
		Expect(k8sClient.Update(ctx, svc)).To(Succeed())
		sa := &corev1.ServiceAccount{Namespace: ns, Name: "chat-epp"}
		Expect(k8sClient.Delete(ctx, sa)).To(Succeed())
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		// The namespace's ServiceAccount quota is full, and stays full.
		full := interceptor.NewClient(base, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.ServiceAccount); ok {
					return errors.New("exceeded quota: tenant-baseline")
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		_, _ = (&InferenceDeploymentReconciler{Client: full, Scheme: k8sClient.Scheme()}).Reconcile(ctx, req)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, req.NamespacedName, delegatedPool()))).To(BeTrue(),
			"the pool still sends its requests to a Service this deployment does not own")
	})
})

var _ = Describe("a mode turned on while engines change port", func() {
	// Mutation that turns this red: write the pool without looking at the engines' ports.
	It("publishes no pool until every engine serves the pool's port", func() {
		const ns = "delegated-port"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: ns})).To(Succeed())
		infd := delegatedInfD(ns, "chat", "")
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(infd)}
		r := &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, req.NamespacedName, dep)).To(Succeed())
		old := &corev1.Pod{Name: "chat-old", Namespace: ns, Labels: dep.Spec.Template.Labels, Spec: *dep.Spec.Template.Spec.DeepCopy()}
		Expect(k8sClient.Create(ctx, old)).To(Succeed())

		// One update does both, which the port rule allows because the mode was off before it.
		body := []byte(`{"spec":{"endpointSelection":"Delegated","port":8091}}`)
		Expect(k8sClient.Patch(ctx, delegatedInfD(ns, "chat", ""), client.RawPatch(types.MergePatchType, body))).To(Succeed())
		res, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, req.NamespacedName, delegatedPool()))).To(BeTrue(), "the picker would send requests to a port the old engine does not serve")
		Expect(res.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", 10*time.Second)))
		got := &platformv1.InferenceDeployment{}
		Expect(k8sClient.Get(ctx, req.NamespacedName, got)).To(Succeed())
		c := meta.FindStatusCondition(got.Status.Conditions, platformv1.ConditionDelegatedRoutingReady)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal("EnginesRollingOut"))

		Expect(k8sClient.Delete(ctx, old, client.GracePeriodSeconds(0))).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, delegatedPool())).To(Succeed())
	})
})

var _ = Describe("what delegated routing must not disturb", func() {
	start := func(ns string) (reconcile.Request, *InferenceDeploymentReconciler) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: ns})).To(Succeed())
		infd := delegatedInfD(ns, "chat", delegatedMode)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		r := &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(infd)}
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		return req, r
	}
	poolPort := func(key types.NamespacedName) int64 {
		GinkgoHelper()
		pool := delegatedPool()
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		ports, _, _ := unstructured.NestedSlice(pool.Object, "spec", "targetPorts")
		Expect(ports).To(HaveLen(1))
		return ports[0].(map[string]any)["number"].(int64)
	}

	// Mutation that turns this red: look at the engines' ports only when there is no pool yet.
	It("keeps a pool's port while engines serve it, though the mode went off and on unseen", func() {
		req, r := start("delegated-unseen-off")
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, req.NamespacedName, dep)).To(Succeed())
		old := &corev1.Pod{Name: "chat-old", Namespace: req.Namespace, Labels: dep.Spec.Template.Labels, Spec: *dep.Spec.Template.Spec.DeepCopy()}
		Expect(k8sClient.Create(ctx, old)).To(Succeed())
		for _, body := range []string{`{"spec":{"endpointSelection":"Service","port":8091}}`, `{"spec":{"endpointSelection":"Delegated"}}`} {
			Expect(k8sClient.Patch(ctx, delegatedInfD(req.Namespace, req.Name, ""), client.RawPatch(types.MergePatchType, []byte(body)))).To(Succeed())
		}
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(poolPort(req.NamespacedName)).To(Equal(int64(8090)), "the only engine there is serves the old port")
		Expect(k8sClient.Delete(ctx, old, client.GracePeriodSeconds(0))).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(poolPort(req.NamespacedName)).To(Equal(int64(8091)))
	})

	// Mutation that turns this red: return the picker's error from Reconcile, which puts the whole deployment on the error backoff.
	It("keeps the engines' own schedule when the picker cannot be written", func() {
		req, _ := start("delegated-schedule")
		Expect(k8sClient.Delete(ctx, &corev1.ServiceAccount{Name: "chat-epp", Namespace: req.Namespace})).To(Succeed())
		body := []byte(`{"spec":{"autoscaling":{"maxReplicas":2}}}`)
		Expect(k8sClient.Patch(ctx, delegatedInfD(req.Namespace, req.Name, ""), client.RawPatch(types.MergePatchType, body))).To(Succeed())
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		full := interceptor.NewClient(base, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.ServiceAccount); ok {
					return errors.New("exceeded quota: tenant-baseline")
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		res, err := (&InferenceDeploymentReconciler{Client: full, Scheme: k8sClient.Scheme()}).Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred(), "an error puts the next autoscaling reading on an exponential backoff")
		Expect(res.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", autoscaleInterval)))
		got := &platformv1.InferenceDeployment{}
		Expect(k8sClient.Get(ctx, req.NamespacedName, got)).To(Succeed())
		c := meta.FindStatusCondition(got.Status.Conditions, platformv1.ConditionDelegatedRoutingReady)
		Expect(c.Reason).To(Equal("SyncFailed"))
		Expect(c.Message).To(ContainSubstring("exceeded quota"))
	})
})

// The tenant bundle gives a container without its own 64Gi of ephemeral storage and caps the namespace at 800Gi, so a dozen Pods that name none leave no room for a picker's replacement.
//
// Mutation that turns this red: drop ephemeral-storage from the picker's resources.
func TestAPickerNamesEveryResourceTheTenantQuotaCounts(t *testing.T) {
	var d appsv1.Deployment
	mutatePickerDeployment(delegatedFixture(), &d, "i")
	res := d.Spec.Template.Spec.Containers[0].Resources
	for name, list := range map[string]corev1.ResourceList{"requests": res.Requests, "limits": res.Limits} {
		for _, r := range []corev1.ResourceName{corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
			if q, ok := list[r]; !ok || q.Value() > 2<<30 {
				t.Errorf("%s.%s is %s, so the namespace's default or more is counted for a picker", name, r, q.String())
			}
		}
	}
}
