package controller

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// countedWrites counts the Deployment updates that are sent.
// The API server stores nothing for one that changes nothing, so the stored copy cannot show it.
type countedWrites struct {
	client.Client
	updates int
}

func (c *countedWrites) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*appsv1.Deployment); ok {
		c.updates++
	}
	return c.Client.Update(ctx, obj, opts...)
}

var _ = Describe("a model the platform downloads", func() {
	const ns = "model-fetch"
	ctx := context.Background()
	BeforeEach(func() {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{Name: ns}))).To(Succeed())
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.ServiceAccount{Name: modelReaderName, Namespace: ns}))).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.DeleteAllOf(ctx, &platformv1.InferenceDeployment{}, client.InNamespace(ns))).To(Succeed())
			Expect(k8sClient.DeleteAllOf(ctx, &appsv1.Deployment{}, client.InNamespace(ns))).To(Succeed())
		})
	})
	in := func(infd *platformv1.InferenceDeployment, name string) *platformv1.InferenceDeployment {
		infd.Name, infd.Namespace = name, ns
		infd.UID, infd.ResourceVersion, infd.Generation = "", "", 0
		return infd
	}

	// Mutations that turn this red: drop any one of the rules on spec.model.manifestSHA256, and leave spec.engine to hf:// alone.
	DescribeTable("is refused by the API server where it cannot work", func(want string, change func(*platformv1.InferenceDeployment)) {
		for name, infd := range map[string]*platformv1.InferenceDeployment{"generic": genericInfD(), "vllm": engineInfD(platformv1.AdmissionModeOff)} {
			d := in(fetched(infd), "refused-"+name)
			change(d)
			err := k8sClient.Create(ctx, d, client.DryRunAll)
			if want == "" {
				Expect(err).NotTo(HaveOccurred(), name)
				continue
			}
			Expect(err).To(MatchError(ContainSubstring(want)), name)
		}
	},
		Entry("not refused as it is", "", func(*platformv1.InferenceDeployment) {}),
		Entry("the Hub", "requires model.storageUri of the form s3://", func(d *platformv1.InferenceDeployment) { d.Spec.Model.StorageURI = "hf://org/model" }),
		Entry("a bucket alone", "requires model.storageUri of the form s3://", func(d *platformv1.InferenceDeployment) { d.Spec.Model.StorageURI = "s3://models" }),
		Entry("an empty part", "requires model.storageUri of the form s3://", func(d *platformv1.InferenceDeployment) { d.Spec.Model.StorageURI = "s3://models/serve-a//r1" }),
		Entry("a way out", "requires model.storageUri of the form s3://", func(d *platformv1.InferenceDeployment) { d.Spec.Model.StorageURI = "s3://models/serve-a/../serve-b/r1" }),
		Entry("a query", "requires model.storageUri of the form s3://", func(d *platformv1.InferenceDeployment) { d.Spec.Model.StorageURI = "s3://models/serve-a/r1?x=1" }),
		Entry("a digest that is none", "manifestSHA256", func(d *platformv1.InferenceDeployment) { d.Spec.Model.ManifestSHA256 = "sha256:" + fetchDigest }),
		Entry("the KServe backend", "refuses backend KServe", func(d *platformv1.InferenceDeployment) { d.Spec.Backend = platformv1.BackendKServe }),
	)

	It("is not asked of a pinned engine by an address alone", func() {
		d := in(fetched(engineInfD(platformv1.AdmissionModeOff)), "no-pin")
		d.Spec.Model.ManifestSHA256 = ""
		Expect(k8sClient.Create(ctx, d)).To(MatchError(ContainSubstring("with model.manifestSHA256")))
	})

	// The rendering replaces whole containers, so a value the API server fills in would be written away again on every look and never settle.
	// Mutations that turn this red: leave out the token's lifetime or its volume's mode, and write no defaults on the init container.
	It("is rendered as the API server stores it, and goes again without a trace", func() {
		c := &countedWrites{Client: k8sClient}
		r := &InferenceDeploymentReconciler{Client: c, Scheme: k8sClient.Scheme(), ModelFetchImage: fetchImage}
		for name, infd := range map[string]*platformv1.InferenceDeployment{"generic": genericInfD(), "vllm": engineInfD(platformv1.AdmissionModeOff)} {
			key := types.NamespacedName{Namespace: ns, Name: "stored-" + name}
			address := infd.Spec.Model.StorageURI
			Expect(k8sClient.Create(ctx, in(fetched(infd), key.Name))).To(Succeed())
			look := func() *appsv1.Deployment {
				GinkgoHelper()
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
				var dep appsv1.Deployment
				Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
				return &dep
			}
			first := look()
			Expect(first.Spec.Template.Spec.InitContainers).To(HaveLen(1))
			Expect(first.Spec.Template.Spec.ServiceAccountName).To(Equal(modelReaderName))
			c.updates = 0
			look()
			Expect(c.updates).To(BeZero(), "%s: a second look wrote the Deployment again", name)

			var stored platformv1.InferenceDeployment
			Expect(k8sClient.Get(ctx, key, &stored)).To(Succeed())
			stored.Spec.Model.StorageURI, stored.Spec.Model.ManifestSHA256 = address, ""
			Expect(k8sClient.Update(ctx, &stored)).To(Succeed())
			pod := look().Spec.Template.Spec
			Expect(pod.InitContainers).To(BeEmpty())
			Expect(pod.ServiceAccountName + pod.DeprecatedServiceAccount).To(BeEmpty())
			for _, v := range pod.Volumes {
				Expect(v.Name).NotTo(HavePrefix("model"))
			}
			Expect(strings.Join(pod.Containers[0].Args, " ")).To(ContainSubstring(strings.TrimPrefix(address, "hf://")))
		}
	})

	// Mutation that turns this red: refuse without looking at the replicas.
	It("can be scaled down while the operator cannot download it", func() {
		key := types.NamespacedName{Namespace: ns, Name: "shrink"}
		d := in(fetched(genericInfD()), key.Name)
		d.Spec.Replicas = 3
		Expect(k8sClient.Create(ctx, d)).To(Succeed())
		for _, image := range []string{fetchImage, ""} {
			r := &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), ModelFetchImage: image}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			var stored platformv1.InferenceDeployment
			Expect(k8sClient.Get(ctx, key, &stored)).To(Succeed())
			var dep appsv1.Deployment
			Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
			Expect(*dep.Spec.Replicas).To(Equal(stored.Spec.Replicas))
			stored.Spec.Replicas = 1
			Expect(k8sClient.Update(ctx, &stored)).To(Succeed())
		}
	})
})
