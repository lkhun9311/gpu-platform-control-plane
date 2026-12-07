package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// The other weight cache specs call Reconcile or the map function by hand, so they cannot see whether a namespace label starts a reconcile.
// This one runs the controller under a real manager, so deleting the Namespace watch or flipping its condition leaves the engine on its emptyDir and fails here.
var _ = Describe("the engine weight cache's Namespace watch", func() {
	const nsName = "weight-cache-watch"
	const dir = "/var/lib/gpuaas/hf-cache"

	It("moves an engine to its hostPath when its namespace is opted in, with nothing else changed", func(specCtx SpecContext) {
		ns := &corev1.Namespace{}
		ns.SetName(nsName)
		Expect(k8sClient.Create(specCtx, ns)).To(Succeed())
		infd := engineInfD("")
		infd.Namespace = nsName
		Expect(k8sClient.Create(specCtx, infd)).To(Succeed())
		DeferCleanup(func(ctx context.Context) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, infd))).To(Succeed())
		})

		mgr, err := manager.New(cfg, manager.Options{
			Scheme:  scheme.Scheme,
			Metrics: metricsserver.Options{BindAddress: "0"},
			// Another spec may build a controller of the same name in this process.
			Controller: config.Controller{SkipNameValidation: new(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&InferenceDeploymentReconciler{
			Client: mgr.GetClient(), Scheme: mgr.GetScheme(), APIReader: mgr.GetAPIReader(), EngineWeightCacheDir: dir,
		}).SetupWithManager(mgr)).To(Succeed())

		// The manager is stopped before the spec ends, so it cannot reconcile objects the next spec drives by hand.
		mgrCtx, stop := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()
		DeferCleanup(func() {
			stop()
			Eventually(done, 30*time.Second).Should(BeClosed())
		})

		key := types.NamespacedName{Name: infd.Name, Namespace: nsName}
		cache := func(g Gomega) corev1.Volume {
			dep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(specCtx, key, dep)).To(Succeed())
			for _, v := range dep.Spec.Template.Spec.Volumes {
				if v.Name == "hf-cache" {
					return v
				}
			}
			g.Expect("no hf-cache volume").To(BeEmpty())
			return corev1.Volume{}
		}

		By("waiting for the engine to render on an emptyDir, since the namespace has not opted in")
		Eventually(func(g Gomega) {
			g.Expect(cache(g).EmptyDir).NotTo(BeNil())
		}, 30*time.Second, 100*time.Millisecond).Should(Succeed())

		By("opting the namespace in, without touching the InferenceDeployment")
		got := &corev1.Namespace{}
		Expect(k8sClient.Get(specCtx, types.NamespacedName{Name: nsName}, got)).To(Succeed())
		patch := client.MergeFrom(got.DeepCopy())
		got.Labels = map[string]string{weightCacheOptInLabel: weightCacheOptInHostPath}
		Expect(k8sClient.Patch(specCtx, got, patch)).To(Succeed())

		// Nothing requeues an engine without autoscaling, so only the Namespace event can explain the move.
		Eventually(func(g Gomega) {
			v := cache(g)
			g.Expect(v.HostPath).NotTo(BeNil())
			g.Expect(v.HostPath.Path).To(Equal(dir + "/" + nsName + "-" + string(got.UID)))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed(),
			"the engine stayed on its emptyDir, so a namespace label change does not reach the controller")
	}, SpecTimeout(2*time.Minute))
})
