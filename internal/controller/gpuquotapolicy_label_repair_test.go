package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The other quota specs call Reconcile by hand, so they cannot see which events start one.
// This one runs the controller under a real manager, because the defect is a missing trigger (issue #824): a
// removed label was only restored when the policy happened to reconcile for some other reason.
var _ = Describe("GPUQuotaPolicy namespace label repair", func() {
	const policyName = "label-repair"
	const targetNS = "tenant-label-repair"

	It("restores a removed enforcement label without the policy being touched", func(specCtx SpecContext) {
		ns := &corev1.Namespace{}
		ns.SetName(targetNS)
		Expect(k8sClient.Create(specCtx, ns)).To(Succeed())

		policy := &platformv1.GPUQuotaPolicy{
			Spec: platformv1.GPUQuotaPolicySpec{
				Tenant:          "team-label-repair",
				TargetNamespace: targetNS,
				Limits:          platformv1.GPUQuotaLimits{GPUCount: 2},
			},
		}
		policy.SetName(policyName)
		Expect(k8sClient.Create(specCtx, policy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) {
			p := &platformv1.GPUQuotaPolicy{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName}, p); err == nil {
				p.Finalizers = nil
				Expect(k8sClient.Update(ctx, p)).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, p))).To(Succeed())
			}
		})

		mgr, err := manager.New(cfg, manager.Options{
			Scheme:  scheme.Scheme,
			Metrics: metricsserver.Options{BindAddress: "0"},
			// Another spec may build a controller of the same name in this process.
			Controller: config.Controller{SkipNameValidation: new(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&GPUQuotaPolicyReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}).
			SetupWithManager(mgr)).To(Succeed())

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

		By("waiting for the policy to sync and label its namespace")
		Eventually(func(g Gomega) {
			got := &platformv1.GPUQuotaPolicy{}
			g.Expect(k8sClient.Get(specCtx, types.NamespacedName{Name: policyName}, got)).To(Succeed())
			g.Expect(got.Status.Phase).To(Equal(phaseSynced))
			n := &corev1.Namespace{}
			g.Expect(k8sClient.Get(specCtx, types.NamespacedName{Name: targetNS}, n)).To(Succeed())
			g.Expect(n.Labels).To(HaveKeyWithValue(platformv1.QuotaEnforcedLabel, platformv1.QuotaEnforcedValue))
		}, 30*time.Second, 100*time.Millisecond).Should(Succeed())

		synced := &platformv1.GPUQuotaPolicy{}
		Expect(k8sClient.Get(specCtx, types.NamespacedName{Name: policyName}, synced)).To(Succeed())

		By("removing the label by hand")
		n := &corev1.Namespace{}
		Expect(k8sClient.Get(specCtx, types.NamespacedName{Name: targetNS}, n)).To(Succeed())
		patch := client.MergeFrom(n.DeepCopy())
		delete(n.Labels, platformv1.QuotaEnforcedLabel)
		Expect(k8sClient.Patch(specCtx, n, patch)).To(Succeed())

		// Well inside the one-minute requeue a degraded policy would get, so only the label change can explain a repair.
		Eventually(func(g Gomega) {
			got := &corev1.Namespace{}
			g.Expect(k8sClient.Get(specCtx, types.NamespacedName{Name: targetNS}, got)).To(Succeed())
			g.Expect(got.Labels).To(HaveKeyWithValue(platformv1.QuotaEnforcedLabel, platformv1.QuotaEnforcedValue))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed(),
			"the label stayed off, so the guards were inactive for a namespace whose policy still read Synced")

		// An unchanged resourceVersion shows nothing wrote the policy, so the repair cannot have come from a policy event.
		after := &platformv1.GPUQuotaPolicy{}
		Expect(k8sClient.Get(specCtx, types.NamespacedName{Name: policyName}, after)).To(Succeed())
		Expect(after.ResourceVersion).To(Equal(synced.ResourceVersion))
	}, SpecTimeout(2*time.Minute))
})
