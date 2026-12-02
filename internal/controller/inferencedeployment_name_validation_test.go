package controller

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The controller names the Service after the InferenceDeployment, and a Service name is a DNS-1035 label.
// A custom resource name is only a DNS-1123 subdomain, so without the CRD rule model.v1 was admitted and its Service create failed on every reconcile.
// Each case is driven through a real apiserver because the rule lives in the CRD, not in Go.
var _ = Describe("InferenceDeployment name validation", func() {
	ctx := context.Background()
	const ns = "infd-name-validation"

	BeforeEach(func() {
		err := k8sClient.Create(ctx, &corev1.Namespace{Name: ns})
		if err != nil {
			Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
		}
	})
	AfterEach(func() {
		Expect(k8sClient.DeleteAllOf(ctx, &platformv1.InferenceDeployment{}, client.InNamespace(ns))).To(Succeed())
		for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}} {
			Expect(k8sClient.DeleteAllOf(ctx, obj, client.InNamespace(ns))).To(Succeed())
		}
	})

	named := func(name string) *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: name, Namespace: ns,
			Spec: platformv1.InferenceDeploymentSpec{
				Model:    platformv1.InferenceModel{Name: "llama3-8b", StorageURI: "s3://models/llama3-8b/v1"},
				Image:    "vllm/vllm-openai:test",
				GPUCount: 1,
				Replicas: 1,
				Port:     8080,
			},
		}
	}

	// refusedBeforeAnyChild asserts the create is refused with the rule's message and that a reconcile of the name then creates nothing.
	refusedBeforeAnyChild := func(name string) {
		err := k8sClient.Create(ctx, named(name))
		Expect(err).To(HaveOccurred(), "the apiserver accepted %q, whose Service could never be created", name)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "refused for a reason other than validation: %v", err)
		Expect(err.Error()).To(ContainSubstring("must be a DNS-1035 label"))

		key := types.NamespacedName{Name: name, Namespace: ns}
		r := &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))).To(BeTrue(),
			"a Deployment exists for a refused name")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Service{}))).To(BeTrue(),
			"a Service exists for a refused name")
	}

	// Mutation that turns this red: drop the regular expression from the CRD rule.
	It("refuses a name with a dot before any child is created", func() {
		refusedBeforeAnyChild("model.v1")
	})

	It("refuses a name that starts with a digit", func() {
		refusedBeforeAnyChild("1model")
	})

	// Mutation that turns this red: drop the length bound from the CRD rule.
	// A 64-character name passes the pattern, so only the bound refuses it.
	It("refuses a name longer than 63 characters", func() {
		refusedBeforeAnyChild("m" + strings.Repeat("a", 63))
	})

	// Mutation that turns this red: tighten the rule past DNS-1035, for example a shorter bound.
	It("accepts a 63-character DNS-1035 label and reconciles it into a Service", func() {
		name := "m" + strings.Repeat("a", 61) + "1"
		Expect(k8sClient.Create(ctx, named(name))).To(Succeed())

		key := types.NamespacedName{Name: name, Namespace: ns}
		r := &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, &corev1.Service{})).To(Succeed())
	})
})
