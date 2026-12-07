package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// These drive Reconcile, so they fail if the flag stops reaching the rendering, which a test of engineCacheFor alone would not notice.
var _ = Describe("the engine weight cache through Reconcile", func() {
	ctx := context.Background()
	const dir = "/var/lib/gpuaas/hf-cache"

	namespace := func(labels map[string]string) *corev1.Namespace {
		n := &corev1.Namespace{}
		n.Name, n.UID, n.Labels = "default", "ns-uid", labels
		return n
	}
	render := func(cacheDir string, objs ...client.Object) (*appsv1.Deployment, error) {
		c := fake.NewClientBuilder().
			WithScheme(k8sClient.Scheme()).
			WithObjects(append(objs, engineInfD(""))...).
			WithStatusSubresource(&platformv1.InferenceDeployment{}).
			Build()
		r := &InferenceDeploymentReconciler{Client: c, Scheme: c.Scheme(), EngineWeightCacheDir: cacheDir}
		key := types.NamespacedName{Name: "qwen", Namespace: "default"}
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			return nil, err
		}
		dep := &appsv1.Deployment{}
		Expect(c.Get(ctx, key, dep)).To(Succeed())
		return dep, nil
	}
	cacheVolume := func(dep *appsv1.Deployment) corev1.Volume {
		for _, v := range dep.Spec.Template.Spec.Volumes {
			if v.Name == "hf-cache" {
				return v
			}
		}
		Fail("no hf-cache volume")
		return corev1.Volume{}
	}
	optIn := map[string]string{weightCacheOptInLabel: weightCacheOptInHostPath}

	It("mounts the namespace's directory when the flag is set and the namespace opted in", func() {
		dep, err := render(dir, namespace(optIn))
		Expect(err).NotTo(HaveOccurred())
		v := cacheVolume(dep)
		Expect(v.HostPath).NotTo(BeNil())
		Expect(v.HostPath.Path).To(Equal(dir + "/default-ns-uid"))
		Expect(dep.Annotations).To(HaveKeyWithValue(weightCacheAnnotation, "hostPath "+dir+"/default-ns-uid"))
	})

	It("keeps the emptyDir and says why for a namespace that enforces baseline", func() {
		dep, err := render(dir, namespace(map[string]string{
			weightCacheOptInLabel: weightCacheOptInHostPath, podSecurityEnforceLabel: "baseline",
		}))
		Expect(err).NotTo(HaveOccurred())
		Expect(cacheVolume(dep).EmptyDir).NotTo(BeNil())
		Expect(dep.Annotations[weightCacheAnnotation]).To(ContainSubstring(`Pod Security "baseline"`))
	})

	It("keeps the emptyDir without the flag, even in an opted-in namespace", func() {
		dep, err := render("", namespace(optIn))
		Expect(err).NotTo(HaveOccurred())
		Expect(cacheVolume(dep).EmptyDir).NotTo(BeNil())
		Expect(dep.Annotations[weightCacheAnnotation]).To(ContainSubstring("--engine-weight-cache-dir"))
	})

	// Guessing an emptyDir here would flip every engine's volume, and restart it, on a passing read failure.
	It("returns an error rather than guessing when the namespace cannot be read", func() {
		_, err := render(dir)
		Expect(err).To(MatchError(ContainSubstring("read namespace default for the engine weight cache")))
	})

	It("enqueues the namespace's InferenceDeployments when the namespace changes", func() {
		c := fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(engineInfD("")).Build()
		r := &InferenceDeploymentReconciler{Client: c, Scheme: c.Scheme(), EngineWeightCacheDir: dir}
		Expect(r.mapNamespaceToInferenceDeployments(ctx, namespace(nil))).To(ConsistOf(
			reconcile.Request{Name: "qwen", Namespace: "default"}))
	})
})
