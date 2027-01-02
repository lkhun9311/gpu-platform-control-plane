package controller

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The second layer in front of the object store's own refusal, asked of a real API server that holds the shipped tenant bundles and everything in config/policy.
var _ = Describe("the address of a tenant's model", Ordered, ContinueOnFailure, func() {
	const (
		ns      = "serve-a"
		plainNS = "no-tenant"
		policy  = "tenant-artifact-prefix"
		own     = "s3://models/serve-a/chat/r1"
		foreign = "s3://models/train-a/chat/r1"
	)
	ctx := context.Background()
	var admin, tenant, api client.Client
	// before is from ahead of the policy, and breaks it.
	var before *platformv1.InferenceDeployment
	deployment := func(ns, name, uri string) *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{Name: name, Namespace: ns, Spec: platformv1.InferenceDeploymentSpec{
			Model: platformv1.InferenceModel{Name: "chat", StorageURI: uri}, Image: "engine:1", Replicas: 1, Port: 8080}}
	}

	BeforeAll(func() {
		root := filepath.Join("..", "..", "config")
		env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(root, "crd", "bases")},
			ErrorIfCRDPathMissing: true, BinaryAssetsDirectory: testEnv.BinaryAssetsDirectory}
		cfg, err := env.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(env.Stop()).To(Succeed()) })
		sch := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(sch)).To(Succeed())
		Expect(platformv1.AddToScheme(sch)).To(Succeed())
		as := func(user string, groups ...string) client.Client {
			c := rest.CopyConfig(cfg)
			if user != "" {
				c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: append(groups, "system:authenticated")}
			}
			cl, err := client.New(c, client.Options{Scheme: sch})
			Expect(err).NotTo(HaveOccurred())
			return cl
		}
		admin, tenant = as(""), as("someone", "tenant:"+ns)
		api = as("system:serviceaccount:control-api:control-api", "system:serviceaccounts", "system:serviceaccounts:control-api")
		applyManifest(ctx, admin, filepath.Join(root, "tenants", ns, "bundle.yaml"))
		Expect(admin.Create(ctx, &corev1.Namespace{Name: plainNS})).To(Succeed())
		Expect(admin.Create(ctx, &rbacv1.ClusterRoleBinding{Name: "releases",
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "control-api", Namespace: "control-api"}}})).To(Succeed())
		before = deployment(ns, "before", foreign)
		before.Finalizers = []string{"example.com/one", "example.com/two"}
		before.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "a", UID: "a", BlockOwnerDeletion: new(true)}}
		Expect(admin.Create(ctx, before)).To(Succeed())
		applyPolicies(ctx, admin)
	})
	create := func(c client.Client, ns, uri string) error {
		return c.Create(ctx, deployment(ns, "new", uri), client.DryRunAll)
	}
	refused := func(err func() error, what ...any) {
		GinkgoHelper()
		// A policy is enforced a moment after it is stored.
		Eventually(err, 10*time.Second, 200*time.Millisecond).Should(MatchError(And(
			ContainSubstring("ValidatingAdmissionPolicy '"+policy+"'"), ContainSubstring("spec.model.storageUri"), ContainSubstring("s3://<bucket>/serve-a/"))), what...)
	}

	// Mutations that turn this red: compare nothing, compare the prefix without the slash that ends it, and match the scheme by its case.
	DescribeTable("is refused outside the tenant's own prefix, whoever writes it", func(uri string) {
		refused(func() error { return create(tenant, ns, uri) })
		refused(func() error { return create(admin, ns, uri) })
	},
		Entry("another tenant's", foreign),
		Entry("a tenant's whose name begins with this one's", "s3://models/serve-a-too/chat/r1"),
		Entry("the bucket itself", "s3://models"),
		Entry("the bucket's root", "s3://models/chat/r1"),
		Entry("no bucket", "s3:///serve-a/chat/r1"),
		Entry("the whole prefix, which names no model", "s3://models/serve-a/"),
		Entry("the scheme in capitals", "S3://models/train-a/chat/r1"),
		Entry("a way out of the prefix", "s3://models/serve-a/../train-a/chat/r1"),
	)

	It("is refused to a release of the control API as a bad request, which its caller is told", func() {
		d := deployment(ns, "released", own)
		Expect(admin.Create(ctx, d)).To(Succeed())
		d.Spec.Model.StorageURI = foreign
		var err error
		refused(func() error { err = api.Update(ctx, d, client.DryRunAll); return err })
		// KubernetesInferenceDeployments.kt answers a 422 with INVALID_ARGUMENT and a 403 as a fault of its own.
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
	})

	// Mutation that turns this red: judge the namespaces without a tenant label too.
	It("is left alone inside the prefix, in another scheme and in no tenant's namespace", func() {
		refused(func() error { return create(tenant, ns, foreign) })
		for _, uri := range []string{own, "s3://other-bucket/serve-a/m", "stub://profile?tokens=8", "hf://org/model", "pvc://claim/path", "models:/clf/1", ""} {
			Expect(create(tenant, ns, uri)).To(Succeed(), uri)
		}
		Expect(create(admin, plainNS, foreign)).To(Succeed())
	})

	// The address can be older than the policy, or than the label that makes the namespace a tenant's.
	// So it is judged again by whatever starts a download of it, and not only when it is written.
	// Mutations that turn this red: judge an address only when it is new, judge a digest only when it is, and refuse to give engines up.
	It("is judged again when a download of it is switched on or changed", func() {
		refused(func() error { return create(tenant, ns, foreign) })
		relabelled := deployment(plainNS, "relabelled", foreign)
		relabelled.Spec.Model.ManifestSHA256, relabelled.Spec.Replicas = fetchDigest, 0
		Expect(admin.Create(ctx, relabelled)).To(Succeed())
		var space corev1.Namespace
		Expect(admin.Get(ctx, client.ObjectKey{Name: plainNS}, &space)).To(Succeed())
		space.Labels["platform.lkhun9311.github.io/tenant"] = ns
		Expect(admin.Update(ctx, &space)).To(Succeed())
		DeferCleanup(func() {
			delete(space.Labels, "platform.lkhun9311.github.io/tenant")
			Expect(admin.Update(ctx, &space)).To(Succeed())
		})
		change := func(d *platformv1.InferenceDeployment, edit func(*platformv1.InferenceDeployment)) error {
			n := d.DeepCopy()
			edit(n)
			return admin.Update(ctx, n, client.DryRunAll)
		}
		digest := func(c string) func(*platformv1.InferenceDeployment) {
			return func(d *platformv1.InferenceDeployment) { d.Spec.Model.ManifestSHA256 = strings.Repeat(c, 64) }
		}
		refused(func() error { return change(before, digest("a")) })
		for what, edit := range map[string]func(*platformv1.InferenceDeployment){
			"a first engine": func(d *platformv1.InferenceDeployment) { d.Spec.Replicas = 1 },
			"an autoscaler": func(d *platformv1.InferenceDeployment) {
				d.Spec.Autoscaling = &platformv1.InferenceAutoscaling{MinReplicas: 1, MaxReplicas: 2}
			},
			"a first engine with another digest": func(d *platformv1.InferenceDeployment) { digest("b")(d); d.Spec.Replicas = 1 },
		} {
			By(what)
			refused(func() error { return change(relabelled, edit) })
		}
		// A way out stays open, and so does what the garbage collector writes.
		for what, edit := range map[string]func(*platformv1.InferenceDeployment){
			"the digest taken off":  func(d *platformv1.InferenceDeployment) { d.Spec.Model.ManifestSHA256 = "" },
			"the address corrected": func(d *platformv1.InferenceDeployment) { d.Spec.Model.StorageURI = own },
			// No engine is asked for, so nothing downloads until a later change, which is judged then.
			"another digest with no engine": digest("b"),
			"another image with no engine":  func(d *platformv1.InferenceDeployment) { d.Spec.Image = "engine:2" },
			"a label":                       func(d *platformv1.InferenceDeployment) { d.Labels = map[string]string{"a": "b"} },
			"a finalizer":                   func(d *platformv1.InferenceDeployment) { d.Finalizers = []string{"example.com/one"} },
		} {
			Expect(change(relabelled, edit)).To(Succeed(), what)
		}
	})

	It("does not keep the engines of a download from being given up", func() {
		refused(func() error { return create(tenant, ns, foreign) })
		d := deployment(plainNS, "many", foreign)
		d.Spec.Model.ManifestSHA256, d.Spec.Replicas = fetchDigest, 3
		// The spec before this one takes the tenant's label off the namespace, and the policy sees that a moment later.
		Eventually(func() error { return admin.Create(ctx, d.DeepCopy()) }, 10*time.Second, 200*time.Millisecond).Should(Succeed())
		Expect(admin.Get(ctx, client.ObjectKeyFromObject(d), d)).To(Succeed())
		var space corev1.Namespace
		Expect(admin.Get(ctx, client.ObjectKey{Name: plainNS}, &space)).To(Succeed())
		space.Labels["platform.lkhun9311.github.io/tenant"] = ns
		Expect(admin.Update(ctx, &space)).To(Succeed())
		DeferCleanup(func() {
			delete(space.Labels, "platform.lkhun9311.github.io/tenant")
			Expect(admin.Update(ctx, &space)).To(Succeed())
		})
		lower := func(edits ...func(*platformv1.InferenceDeployment)) error {
			n := d.DeepCopy()
			n.Spec.Replicas = 1
			for _, e := range edits {
				e(n)
			}
			return admin.Update(ctx, n, client.DryRunAll)
		}
		none := func(n *platformv1.InferenceDeployment) { n.Spec.Replicas = 0 }
		// One engine that stays can be a new Pod, which downloads again, as here behind another image.
		for what, edits := range map[string][]func(*platformv1.InferenceDeployment){
			"fewer engines": nil,
			"fewer engines with another digest": {func(n *platformv1.InferenceDeployment) {
				n.Spec.Model.ManifestSHA256 = strings.Repeat("b", 64)
			}},
			"fewer engines with another image": {func(n *platformv1.InferenceDeployment) { n.Spec.Image = "engine:2" }},
			// The count is only where an autoscaler starts from, so zero does not mean no engine.
			"none, under the platform's autoscaler": {none, func(n *platformv1.InferenceDeployment) {
				n.Spec.Autoscaling = &platformv1.InferenceAutoscaling{MinReplicas: 1, MaxReplicas: 2}
			}},
			"none, under somebody else's autoscaler": {none, func(n *platformv1.InferenceDeployment) {
				n.Spec.ReplicasOwner = platformv1.ReplicasOwnerExternal
			}},
		} {
			refused(func() error { return lower(edits...) }, what)
		}
		Expect(lower(none)).To(Succeed())
		Expect(lower(func(n *platformv1.InferenceDeployment) { n.Spec.Model.ManifestSHA256 = "" })).To(Succeed())
	})

	// Refusing any other update would hold an object from before the policy, or its owner, in deletion forever.
	// Mutations that turn this red: judge every update, and judge none.
	It("is judged when it changes and not when anything else does", func() {
		refused(func() error { return create(tenant, ns, foreign) })
		d := before.DeepCopy()
		change := func(edit func(*platformv1.InferenceDeployment)) error {
			n := d.DeepCopy()
			edit(n)
			return admin.Update(ctx, n, client.DryRunAll)
		}
		other := func(n *platformv1.InferenceDeployment) { n.Spec.Model.StorageURI = "s3://models/train-a/chat/r2" }
		letsGo := func() {
			GinkgoHelper()
			refused(func() error { return change(other) })
			Expect(change(func(n *platformv1.InferenceDeployment) { n.Spec.Model.StorageURI = own })).To(Succeed())
			Expect(change(func(n *platformv1.InferenceDeployment) { n.Spec.Replicas = 0 })).To(Succeed())
			Expect(change(func(n *platformv1.InferenceDeployment) { n.Labels = map[string]string{"a": "b"} })).To(Succeed())
			Expect(change(func(n *platformv1.InferenceDeployment) { n.Finalizers = n.Finalizers[1:] })).To(Succeed())
			Expect(change(func(n *platformv1.InferenceDeployment) { n.OwnerReferences = nil })).To(Succeed())
			Expect(change(func(n *platformv1.InferenceDeployment) { n.OwnerReferences[0].BlockOwnerDeletion = new(false) })).To(Succeed())
		}
		letsGo()
		Expect(tenant.Delete(ctx, d)).To(Succeed())
		Expect(admin.Get(ctx, client.ObjectKeyFromObject(before), d)).To(Succeed())
		Expect(d.DeletionTimestamp).NotTo(BeNil())
		letsGo()
		d.Finalizers = nil
		Expect(admin.Update(ctx, d)).To(Succeed())
		Expect(apierrors.IsNotFound(admin.Get(ctx, client.ObjectKeyFromObject(before), d))).To(BeTrue())
	})
})
