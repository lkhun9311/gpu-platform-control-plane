package controller

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// What hack/model-release/contain.py may do with the right to patch a Pod, asked of a real API server that holds config/release-containment.
var _ = Describe("the right to take a replica out of its Service", Ordered, func() {
	const (
		ns       = "serve-a"
		user     = "system:serviceaccount:control-api:release-containment"
		instance = "app.kubernetes.io/instance"
		mark     = "platform.lkhun9311.github.io/taken-out-of"
	)
	ctx := context.Background()
	var admin, containment, impersonated client.Client

	pod := func(ns, name string) *corev1.Pod {
		p := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "engine:1"}}}}
		infd := &platformv1.InferenceDeployment{}
		infd.Name, infd.Namespace = "chat", ns
		// What the operator renders is asked of the operator, so a label it renames is missed here and not on a cluster.
		p.Name, p.Namespace, p.Labels = name, ns, infdLabels(infd)
		return p
	}
	patchPod := func(as client.Client, p *corev1.Pod, change map[string]any) error {
		raw, err := json.Marshal(change)
		Expect(err).NotTo(HaveOccurred())
		return as.Patch(ctx, p, client.RawPatch(types.MergePatchType, raw), client.DryRunAll)
	}
	patch := func(ns string, change map[string]any) error {
		return patchPod(containment, pod(ns, "engine"), change)
	}
	token := func(seconds int64) (string, error) {
		account := &corev1.ServiceAccount{}
		account.Name, account.Namespace = "release-containment", "control-api"
		asked := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds}}
		err := admin.SubResource("token").Create(ctx, account, asked)
		return asked.Status.Token, err
	}
	labels := func(l map[string]any) map[string]any {
		return map[string]any{"metadata": map[string]any{"labels": l}}
	}
	out := func() map[string]any { return map[string]any{instance: nil, mark: "chat"} }

	BeforeAll(func() {
		root := filepath.Join("..", "..", "config")
		env := &envtest.Environment{BinaryAssetsDirectory: testEnv.BinaryAssetsDirectory}
		cfg, err := env.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(env.Stop()).To(Succeed()) })
		admin, err = client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		as := rest.CopyConfig(cfg)
		as.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:authenticated"}}
		impersonated, err = client.New(as, client.Options{Scheme: clientgoscheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		for _, n := range []string{ns, "other", "control-api"} {
			o := &corev1.Namespace{}
			o.Name = n
			Expect(admin.Create(ctx, o)).To(Succeed())
			account := &corev1.ServiceAccount{}
			account.Name, account.Namespace = "default", n
			Expect(client.IgnoreAlreadyExists(admin.Create(ctx, account))).To(Succeed())
			Expect(admin.Create(ctx, pod(n, "engine"))).To(Succeed())
		}
		applyManifest(ctx, admin, filepath.Join(root, "release-containment", "policy", "account.yaml"))
		applyManifest(ctx, admin, filepath.Join(root, "release-containment", "policy", "policy.yaml"))
		applyManifest(ctx, admin, filepath.Join(root, "release-containment", "rights", "rbac.yaml"))
		// The API server compiles a policy a moment after it stored it.
		Eventually(func() error { _, err := token(3600); return err }, "30s", "200ms").Should(Satisfy(apierrors.IsForbidden))
		short, err := token(600)
		Expect(err).NotTo(HaveOccurred())
		held := rest.AnonymousClientConfig(cfg)
		held.BearerToken = short
		containment, err = client.New(held, client.Options{Scheme: clientgoscheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error { return patch(ns, labels(map[string]any{"x": "y"})) }, "30s", "200ms").Should(MatchError(ContainSubstring("ValidatingAdmissionPolicy 'release-containment'")))
	})

	It("takes the label off and records what it was", func() {
		Expect(patch(ns, labels(out()))).To(Succeed())
	})
	It("changes nothing else about the Pod", func() {
		image := labels(out())
		image["spec"] = map[string]any{"containers": []any{map[string]any{"name": "server", "image": "engine:2"}}}
		more, moved, unnamed, annotated := out(), out(), out(), labels(out())
		more["app.kubernetes.io/name"] = nil
		moved[instance] = "other"
		unnamed[mark] = "other"
		annotated["metadata"].(map[string]any)["annotations"] = map[string]any{"a": "b"}
		for what, change := range map[string]map[string]any{"its image": image, "another label": labels(more), "the Service it is behind": labels(moved),
			"a false record": labels(unnamed), "an annotation": annotated} {
			Expect(patch(ns, change)).To(Satisfy(apierrors.IsForbidden), what)
		}
	})
	It("touches no Pod that is not an engine the operator rendered", func() {
		for _, missing := range []string{appNameLabel, "app.kubernetes.io/managed-by", "platform.lkhun9311.github.io/tenant"} {
			other := pod(ns, "other-"+strings.ReplaceAll(missing[strings.LastIndex(missing, "/")+1:], "-", ""))
			other.Labels[missing] = "else"
			Expect(admin.Create(ctx, other)).To(Succeed())
			Expect(patchPod(containment, other, labels(out()))).To(MatchError(ContainSubstring("may only touch an engine")), missing)
		}
	})
	It("takes out a replica its ReplicaSet no longer holds", func() {
		// Such a Pod has no pod-template-hash, so the policy must not ask for one.
		Expect(pod(ns, "engine").Labels).NotTo(HaveKey("pod-template-hash"))
		Expect(patch(ns, labels(out()))).To(Succeed())
	})
	It("works with a token that ends within a quarter of an hour, and with nothing else", func() {
		_, err := token(900)
		Expect(err).NotTo(HaveOccurred())
		_, err = token(901)
		Expect(err).To(Satisfy(apierrors.IsForbidden))
		Expect(patchPod(impersonated, pod(ns, "engine"), labels(out()))).To(MatchError(ContainSubstring("a token issued for it")))
	})
	It("holds no other account's token to that", func() {
		account := &corev1.ServiceAccount{}
		account.Name, account.Namespace = "default", "control-api"
		Expect(admin.SubResource("token").Create(ctx, account, &authenticationv1.TokenRequest{})).To(Succeed())
	})
	It("lists the endpoints of its own namespace alone and changes none", func() {
		Expect(containment.List(ctx, &discoveryv1.EndpointSliceList{}, client.InNamespace(ns))).To(Succeed())
		Expect(containment.List(ctx, &discoveryv1.EndpointSliceList{}, client.InNamespace("other"))).To(Satisfy(apierrors.IsForbidden))
		slice := &discoveryv1.EndpointSlice{AddressType: discoveryv1.AddressTypeIPv4}
		slice.Name, slice.Namespace = "chat-x", ns
		Expect(containment.Create(ctx, slice)).To(Satisfy(apierrors.IsForbidden))
	})
	It("reads the deployments of its own namespace alone and changes none", func() {
		get := func(verb, ns string) bool {
			asked := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: user, ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: ns, Verb: verb, Group: platformv1.GroupVersion.Group, Resource: "inferencedeployments", Name: "chat"}}}
			Expect(admin.Create(ctx, asked)).To(Succeed())
			return asked.Status.Allowed
		}
		Expect(get("get", ns)).To(BeTrue())
		Expect(get("get", "other")).To(BeFalse())
		for _, verb := range []string{"patch", "update", "delete", "create"} {
			Expect(get(verb, ns)).To(BeFalse(), verb)
		}
	})
	It("reaches no other namespace and no other verb", func() {
		Expect(patch("other", labels(out()))).To(Satisfy(apierrors.IsForbidden))
		Expect(containment.Delete(ctx, pod(ns, "engine"))).To(Satisfy(apierrors.IsForbidden))
		Expect(containment.List(ctx, &corev1.PodList{}, client.InNamespace(ns))).To(Satisfy(apierrors.IsForbidden))
	})
})
