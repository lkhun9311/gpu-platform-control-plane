package controller

import (
	"context"
	"encoding/json"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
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
	var admin, containment client.Client

	pod := func(ns, name string) *corev1.Pod {
		p := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "engine:1"}}}}
		p.Name, p.Namespace, p.Labels = name, ns, map[string]string{instance: "chat", "app.kubernetes.io/name": "inferencedeployment"}
		return p
	}
	patch := func(ns string, change map[string]any) error {
		raw, err := json.Marshal(change)
		Expect(err).NotTo(HaveOccurred())
		return containment.Patch(ctx, pod(ns, "engine"), client.RawPatch(types.MergePatchType, raw), client.DryRunAll)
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
		containment, err = client.New(as, client.Options{Scheme: clientgoscheme.Scheme})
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
		for _, f := range []string{"rbac.yaml", "policy.yaml"} {
			applyManifest(ctx, admin, filepath.Join(root, "release-containment", f))
		}
		// The API server compiles a policy a moment after it stored it.
		Eventually(func() error { return patch(ns, labels(map[string]any{"x": "y"})) }, "30s", "200ms").Should(Satisfy(apierrors.IsForbidden))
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
	It("reaches no other namespace and no other verb", func() {
		Expect(patch("other", labels(out()))).To(Satisfy(apierrors.IsForbidden))
		Expect(containment.Delete(ctx, pod(ns, "engine"))).To(Satisfy(apierrors.IsForbidden))
		Expect(containment.List(ctx, &corev1.PodList{}, client.InNamespace(ns))).To(Satisfy(apierrors.IsForbidden))
	})
})
