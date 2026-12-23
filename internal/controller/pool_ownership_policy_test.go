package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// Who may make a pool, or a reference to one, in a tenant's namespace, asked of a real API server that holds the shipped tenant bundles and everything in config/policy.
//
// The policies are read as a directory and not by name, so on a tree without the pool policy these specs fail on what is admitted.
var _ = Describe("the ownership of a tenant's pools", Ordered, ContinueOnFailure, func() {
	const (
		tenantA = "serve-a"
		tenantB = "train-a"
		plainNS = "no-tenant"
	)
	ctx := context.Background()
	var cfg *rest.Config
	var sch *runtime.Scheme
	var admin client.Client
	// before is stored ahead of the policies, one of each kind they judge, and each breaks them.
	var before []*unstructured.Unstructured
	// stray is a pool from then in the right shape, which something else controls.
	var stray *unstructured.Unstructured

	apply := func(path string) {
		GinkgoHelper()
		raw, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		for doc := range strings.SplitSeq(string(raw), "\n---\n") {
			u := &unstructured.Unstructured{}
			Expect(yaml.Unmarshal([]byte(doc), &u.Object)).To(Succeed(), path)
			// A kustomization is read by kustomize and is no object.
			if len(u.Object) == 0 || u.GetKind() == "Kustomization" || u.GetKind() == "" {
				continue
			}
			Expect(admin.Create(ctx, u)).To(Succeed(), "%s %s of %s", u.GetKind(), u.GetName(), path)
		}
	}
	BeforeAll(func() {
		root := filepath.Join("..", "..", "config")
		env := &envtest.Environment{
			CRDDirectoryPaths: []string{filepath.Join(root, "crd", "bases"), filepath.Join(root, "inference-extension-crds"),
				filepath.Join(root, "gateway-api-crds")},
			ErrorIfCRDPathMissing: true, BinaryAssetsDirectory: testEnv.BinaryAssetsDirectory,
		}
		var err error
		cfg, err = env.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(env.Stop()).To(Succeed()) })
		sch = runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(sch)).To(Succeed())
		Expect(platformv1.AddToScheme(sch)).To(Succeed())
		admin, err = client.New(cfg, client.Options{Scheme: sch})
		Expect(err).NotTo(HaveOccurred())
		// The retired group's pool, whose schema matters to no rule: only its group is looked at.
		retired := &apiextensionsv1.CustomResourceDefinition{Name: "inferencepools.inference.networking.x-k8s.io",
			Annotations: map[string]string{"api-approved.kubernetes.io": "https://github.com/kubernetes-sigs/gateway-api-inference-extension/pull/1173"},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: "inference.networking.x-k8s.io", Scope: apiextensionsv1.NamespaceScoped,
				Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "inferencepools", Singular: "inferencepool", Kind: "InferencePool"},
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1alpha2", Served: true, Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: new(true)}}}}}}
		_, err = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{retired}})
		Expect(err).NotTo(HaveOccurred())
		apply(filepath.Join(root, "tenants", tenantA, "bundle.yaml"))
		apply(filepath.Join(root, "tenants", tenantB, "bundle.yaml"))
		Expect(admin.Create(ctx, &corev1.Namespace{Name: plainNS})).To(Succeed())
	})

	object := func(apiVersion, kind, ns, name string, spec map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind, "spec": spec}}
		u.SetNamespace(ns)
		u.SetName(name)
		return u
	}
	// pool is the one the operator renders for the deployment called name, before edit changes it.
	pool := func(ns, name string, edit func(*unstructured.Unstructured)) *unstructured.Unstructured {
		infd := &platformv1.InferenceDeployment{Name: name, Namespace: ns, UID: "uid", Spec: platformv1.InferenceDeploymentSpec{Port: 8090}}
		u := newInferencePool()
		u.SetNamespace(ns)
		u.SetName(name)
		u.Object["spec"] = map[string]any{}
		mutateInferencePool(infd, u)
		u.SetOwnerReferences(ownerOf(infd))
		if edit != nil {
			edit(u)
		}
		return u
	}
	selector := func(labels map[string]string) func(*unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) {
			Expect(unstructured.SetNestedStringMap(u.Object, labels, "spec", "selector", "matchLabels")).To(Succeed())
		}
	}
	field := func(v any, path ...string) func(*unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) {
			Expect(unstructured.SetNestedField(u.Object, v, path...)).To(Succeed())
		}
	}
	toPool := func(ns string) map[string]any {
		ref := map[string]any{"group": "inference.networking.k8s.io", "kind": "InferencePool", "name": "chat"}
		if ns != "" {
			ref["namespace"] = ns
		}
		return ref
	}
	route := func(kind, ns string, rule map[string]any) *unstructured.Unstructured {
		return object("gateway.networking.k8s.io/v1", kind, ns, "r", map[string]any{"rules": []any{rule}})
	}
	grant := func(ns, group, kind string) *unstructured.Unstructured {
		return object("gateway.networking.k8s.io/v1beta1", "ReferenceGrant", ns, "g", map[string]any{
			"from": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "namespace": tenantB}},
			"to":   []any{map[string]any{"group": group, "kind": kind}}})
	}
	BeforeAll(func() {
		before = []*unstructured.Unstructured{
			pool(tenantA, "old", selector(map[string]string{"app.kubernetes.io/name": "inferencedeployment"})),
			object("inference.networking.x-k8s.io/v1alpha2", "InferencePool", tenantA, "old", map[string]any{"selector": map[string]any{"app": "x"}}),
			route("HTTPRoute", tenantA, map[string]any{"backendRefs": []any{toPool(tenantB)}}),
			grant(tenantA, "inference.networking.k8s.io", "InferencePool"),
		}
		for _, u := range before {
			u.SetName("old")
			u.SetFinalizers([]string{"example.com/one", "example.com/two"})
			// Two owners, so that losing one can be told from losing all.
			first := ownerOf(&platformv1.InferenceDeployment{Name: "old", UID: "uid"})[0]
			second := first
			second.Name, second.UID, second.Controller, second.BlockOwnerDeletion = "other", "uid-2", nil, nil
			u.SetOwnerReferences([]metav1.OwnerReference{first, second})
			Expect(admin.Create(ctx, u)).To(Succeed(), u.GetKind())
		}
		stray = pool(tenantA, "stray", func(u *unstructured.Unstructured) {
			u.SetOwnerReferences(ownerOf(&platformv1.InferenceDeployment{Name: "other", UID: "uid"}))
		})
		Expect(admin.Create(ctx, stray)).To(Succeed())
		policies, err := filepath.Glob(filepath.Join("..", "..", "config", "policy", "*.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(policies).NotTo(BeEmpty())
		for _, p := range policies {
			apply(p)
		}
	})
	// update asks without storing, as create does.
	update := func(u *unstructured.Unstructured, edit func(*unstructured.Unstructured)) error {
		c := u.DeepCopy()
		edit(c)
		return admin.Update(ctx, c, client.DryRunAll)
	}
	// create asks without storing, so one answer cannot change the next.
	create := func(c client.Client, u *unstructured.Unstructured) error {
		return c.Create(ctx, u.DeepCopy(), client.DryRunAll)
	}
	refused := func(u *unstructured.Unstructured, want string) {
		GinkgoHelper()
		// A policy is enforced a moment after it is stored.
		Eventually(func(g Gomega) {
			err := create(admin, u)
			g.Expect(err).To(HaveOccurred(), "an administrator's %s was admitted", u.GetKind())
			g.Expect(err.Error()).To(And(ContainSubstring("tenant-pool-ownership"), ContainSubstring(want)))
		}, 10*time.Second, 200*time.Millisecond).Should(Succeed())
	}

	It("is no tenant's to write, by RBAC alone", func() {
		tc := rest.CopyConfig(cfg)
		tc.Impersonate = rest.ImpersonationConfig{UserName: "someone", Groups: []string{"tenant:" + tenantA, "system:authenticated"}}
		tenant, err := client.New(tc, client.Options{Scheme: sch})
		Expect(err).NotTo(HaveOccurred())
		Expect(create(tenant, delegatedInfD(tenantA, "chat", delegatedMode))).To(Succeed(), "the tenant's own way in, or the refusals below prove nothing")
		for _, u := range []*unstructured.Unstructured{
			pool(tenantA, "chat", nil),
			route("HTTPRoute", tenantA, map[string]any{"backendRefs": []any{toPool("")}}),
			route("GRPCRoute", tenantA, map[string]any{"backendRefs": []any{toPool("")}}),
			grant(tenantA, "inference.networking.k8s.io", "InferencePool"),
			object("discovery.k8s.io/v1", "EndpointSlice", tenantA, "s", nil),
			object("v1", "Service", tenantA, "s", map[string]any{"ports": []any{map[string]any{"port": int64(1)}}}),
		} {
			Expect(apierrors.IsForbidden(create(tenant, u))).To(BeTrue(), "a tenant may create a %s", u.GetKind())
		}
	})

	DescribeTable("a pool that is not one deployment's own is refused, whoever writes it",
		func(edit func(*unstructured.Unstructured), want string) { refused(pool(tenantA, "chat", edit), want) },
		Entry("it selects every engine of the namespace", selector(map[string]string{"app.kubernetes.io/name": "inferencedeployment"}), "selector"),
		Entry("it selects another deployment's engines", selector(map[string]string{"app.kubernetes.io/name": "inferencedeployment",
			"app.kubernetes.io/instance": "other", "app.kubernetes.io/managed-by": "gpu-platform-control-plane", "platform.lkhun9311.github.io/tenant": tenantA}), "selector"),
		Entry("it selects by the instance label alone", selector(map[string]string{"app.kubernetes.io/instance": "chat"}), "selector"),
		Entry("it asks another picker", field("mine", "spec", "endpointPickerRef", "name"), "picker"),
		Entry("it does without its picker when that is down", field("FailOpen", "spec", "endpointPickerRef", "failureMode"), "picker"),
		Entry("no deployment owns it", func(u *unstructured.Unstructured) { u.SetOwnerReferences(nil) }, "InferenceDeployment"),
		Entry("another deployment owns it", func(u *unstructured.Unstructured) {
			o := u.GetOwnerReferences()
			o[0].Name = "other"
			u.SetOwnerReferences(o)
		}, "InferenceDeployment"),
		// It would keep the pool when the deployment is gone, and the next one of the name would find it foreign.
		Entry("something else owns it as well", func(u *unstructured.Unstructured) {
			u.SetOwnerReferences(append(u.GetOwnerReferences(), metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "c", UID: "uid-2"}))
		}, "InferenceDeployment"),
		Entry("it is of the retired group", func(u *unstructured.Unstructured) {
			u.SetAPIVersion("inference.networking.x-k8s.io/v1alpha2")
			u.Object["spec"] = map[string]any{"selector": map[string]any{"app": "x"}}
		}, "inference.networking.k8s.io"),
	)

	DescribeTable("a reference to another tenant's pool is refused", func(u func() *unstructured.Unstructured, want string) { refused(u(), want) },
		Entry("an HTTPRoute", func() *unstructured.Unstructured {
			return route("HTTPRoute", tenantB, map[string]any{"backendRefs": []any{toPool(tenantA)}})
		}, "another namespace"),
		Entry("a GRPCRoute", func() *unstructured.Unstructured {
			return route("GRPCRoute", tenantB, map[string]any{"backendRefs": []any{toPool(tenantA)}})
		}, "another namespace"),
		Entry("an HTTPRoute that mirrors to it", func() *unstructured.Unstructured {
			mirror := toPool(tenantA)
			mirror["port"] = int64(8090)
			return route("HTTPRoute", tenantB, map[string]any{"backendRefs": []any{toPool("")},
				"filters": []any{map[string]any{"type": "RequestMirror", "requestMirror": map[string]any{"backendRef": mirror}}}})
		}, "mirror"),
		Entry("an HTTPRoute whose backend mirrors to it", func() *unstructured.Unstructured {
			own, mirror := toPool(""), toPool(tenantA)
			mirror["port"] = int64(8090)
			own["filters"] = []any{map[string]any{"type": "RequestMirror", "requestMirror": map[string]any{"backendRef": mirror}}}
			return route("HTTPRoute", tenantB, map[string]any{"backendRefs": []any{own}})
		}, "mirror"),
		Entry("the grant that would let one resolve", func() *unstructured.Unstructured {
			return grant(tenantA, "inference.networking.k8s.io", "InferencePool")
		}, "ReferenceGrant"),
		Entry("a grant to the Service behind it", func() *unstructured.Unstructured { return grant(tenantA, "", "Service") }, "ReferenceGrant"),
	)

	It("leaves alone what crosses no tenant", func() {
		Consistently(func(g Gomega) {
			for _, u := range []*unstructured.Unstructured{
				route("HTTPRoute", tenantA, map[string]any{"backendRefs": []any{toPool("")}}),
				route("HTTPRoute", tenantA, map[string]any{"backendRefs": []any{toPool(tenantA)}}),
				route("HTTPRoute", tenantA, map[string]any{}),
				grant(tenantA, "", "Secret"),
				pool(plainNS, "mine", selector(map[string]string{"app": "mine"})),
				grant(plainNS, "inference.networking.k8s.io", "InferencePool"),
			} {
				g.Expect(create(admin, u)).To(Succeed(), "%s in %s", u.GetKind(), u.GetNamespace())
			}
		}, 2*time.Second, 200*time.Millisecond).Should(Succeed())
	})

	// Deleting an owner with --cascade=orphan has the garbage collector take the reference off, and a refusal there would hold the owner in deletion forever.
	// A finalizer that cannot be taken off holds the object itself in the same way.
	// Mutations that turn this red: judge that update like any other, and let it through whatever else it changes, one field at a time.
	It("lets an object from before the policy lose owners and finalizers, and nothing else with them", func() {
		orphan := func(u *unstructured.Unstructured) { u.SetOwnerReferences(nil) }
		and := func(more func(*unstructured.Unstructured)) func(*unstructured.Unstructured) {
			return func(u *unstructured.Unstructured) {
				orphan(u)
				more(u)
			}
		}
		label := func(u *unstructured.Unstructured) { u.SetLabels(map[string]string{"a": "b"}) }
		annotate := func(u *unstructured.Unstructured) { u.SetAnnotations(map[string]string{"a": "b"}) }
		hold := func(u *unstructured.Unstructured) { u.SetFinalizers([]string{"example.com/one", "example.com/hold"}) }
		// What the garbage collector writes on a live object to break a circle of owners that wait for each other.
		unblock := func(u *unstructured.Unstructured) {
			o := u.GetOwnerReferences()
			for i := range o {
				o[i].BlockOwnerDeletion = new(false)
			}
			u.SetOwnerReferences(o)
		}
		for _, u := range before {
			what := u.GetKind() + " of " + u.GetAPIVersion()
			for name, edit := range map[string]func(*unstructured.Unstructured){
				"nothing but a label": label,
				"a label as well":     and(label),
				"an annotation":       and(annotate),
				"a finalizer":         and(hold),
				"to one owner more": func(u *unstructured.Unstructured) {
					o := u.GetOwnerReferences()
					third := o[1]
					third.UID = "uid-3"
					u.SetOwnerReferences(append(o, third))
				},
				"to block an owner it did not": func(u *unstructured.Unstructured) {
					o := u.GetOwnerReferences()
					o[1].BlockOwnerDeletion = new(true)
					u.SetOwnerReferences(o)
				},
				"its owner for another": func(u *unstructured.Unstructured) {
					o := u.GetOwnerReferences()[:1]
					o[0].UID = "uid-3"
					u.SetOwnerReferences(o)
				},
			} {
				Eventually(func() error { return update(u, edit) }, 10*time.Second, 200*time.Millisecond).
					Should(MatchError(ContainSubstring("tenant-pool-ownership")), "%s changed %s", what, name)
			}
			Expect(update(u, func(u *unstructured.Unstructured) { u.SetOwnerReferences(u.GetOwnerReferences()[1:]) })).To(Succeed(), "%s loses one owner", what)
			Expect(update(u, orphan)).To(Succeed(), "%s loses its owners", what)
			Expect(update(u, unblock)).To(Succeed(), "%s blocks its owners no more", what)
			Expect(update(u, func(u *unstructured.Unstructured) { u.SetFinalizers(u.GetFinalizers()[1:]) })).To(Succeed(), "%s loses one finalizer", what)
		}
		// The way in this would open: a pool that keeps its owner's name and turns to a neighbour's engines.
		neighbour := selector(map[string]string{"app.kubernetes.io/name": "inferencedeployment", "app.kubernetes.io/instance": "other"})
		Expect(update(before[0], and(neighbour))).To(MatchError(ContainSubstring("spec.selector")))
		Expect(update(before[0], and(field("mine", "spec", "endpointPickerRef", "name")))).To(MatchError(ContainSubstring("tenant-pool-ownership")))
		// Once it has no owner to lose, every update of it is judged again.
		orphan(before[0])
		Expect(admin.Update(ctx, before[0])).To(Succeed())
		Expect(update(before[0], label)).To(MatchError(ContainSubstring("spec.selector")))
		Expect(update(before[0], func(u *unstructured.Unstructured) {
			u.SetOwnerReferences(ownerOf(&platformv1.InferenceDeployment{Name: "old", UID: "uid"}))
		})).To(MatchError(ContainSubstring("spec.selector")))

		// Being deleted changes none of this: a finalizer keeps the object, and what it selects or refers to, for as long as it likes.
		// Mutation that turns this red: judge nothing that is being deleted.
		for _, u := range before {
			what := u.GetKind() + " of " + u.GetAPIVersion()
			Expect(admin.Delete(ctx, u)).To(Succeed())
			Expect(admin.Get(ctx, client.ObjectKeyFromObject(u), u)).To(Succeed())
			Expect(u.GetDeletionTimestamp()).NotTo(BeNil())
			Expect(update(u, label)).To(MatchError(ContainSubstring("tenant-pool-ownership")), "%s changes while it is deleted", what)
			u.SetFinalizers(u.GetFinalizers()[1:])
			Expect(admin.Update(ctx, u)).To(Succeed(), "%s loses one finalizer", what)
			u.SetFinalizers(nil)
			Expect(admin.Update(ctx, u)).To(Succeed(), "%s loses its last finalizer", what)
			Expect(apierrors.IsNotFound(admin.Get(ctx, client.ObjectKeyFromObject(u), u))).To(BeTrue(), "%s stays", what)
		}
	})

	// What a create refuses, an update may not reach from a pool that was right.
	// Mutations that turn this red: ask for the owner on create only, let an update drop it, and let one take another where there was none.
	It("keeps a pool its deployment's own through every update", func() {
		good := pool(tenantA, "good", func(u *unstructured.Unstructured) { u.SetFinalizers([]string{"example.com/one"}) })
		Expect(admin.Create(ctx, good)).To(Succeed())
		owned := func(name, kind, apiVersion string) func(*unstructured.Unstructured) {
			return func(u *unstructured.Unstructured) {
				o := ownerOf(&platformv1.InferenceDeployment{Name: name, UID: "uid-2"})
				o[0].Kind, o[0].APIVersion = kind, apiVersion
				u.SetOwnerReferences(o)
			}
		}
		port := field([]any{map[string]any{"number": int64(1)}}, "spec", "targetPorts")
		own := platformv1.GroupVersion.String()
		wrong := map[string]func(*unstructured.Unstructured){
			"another deployment":     owned("other", "InferenceDeployment", own),
			"another kind":           owned("good", "Deployment", own),
			"another group's object": owned("good", "InferenceDeployment", "example.com/v1"),
			// The garbage collector cannot look such an owner up, so it would never remove the pool.
			"a version that is not served": owned("good", "InferenceDeployment", platformv1.GroupVersion.Group+"/v9"),
		}
		refuses := func(want string, edits map[string]func(*unstructured.Unstructured)) {
			GinkgoHelper()
			for name, edit := range edits {
				Expect(update(good, edit)).To(MatchError(And(ContainSubstring("tenant-pool-ownership"), ContainSubstring(want))), name)
			}
		}
		refuses("controller", wrong)
		refuses("controller", map[string]func(*unstructured.Unstructured){
			"another deployment of its name": owned("good", "InferenceDeployment", own),
			"no owner, and another port": func(u *unstructured.Unstructured) {
				u.SetOwnerReferences(nil)
				port(u)
			},
			"one more owner": func(u *unstructured.Unstructured) {
				u.SetOwnerReferences(append(u.GetOwnerReferences(), metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "c", UID: "uid-2"}))
			},
			"an owner that does not control it": func(u *unstructured.Unstructured) {
				o := u.GetOwnerReferences()
				o[0].Controller = nil
				u.SetOwnerReferences(o)
			},
		})
		Expect(update(good, port)).To(Succeed(), "the operator's own repair")
		Expect(update(good, selector(map[string]string{"app": "x"}))).To(MatchError(ContainSubstring("spec.selector")))
		Expect(update(good, field("FailOpen", "spec", "endpointPickerRef", "failureMode"))).To(MatchError(ContainSubstring("spec.endpointPickerRef")))

		// Orphaned, it can be changed and taken back by a deployment of its name, and by nothing else.
		good.SetOwnerReferences(nil)
		Expect(admin.Update(ctx, good)).To(Succeed())
		Expect(update(good, port)).To(Succeed())
		Expect(update(good, owned("good", "InferenceDeployment", own))).To(Succeed())
		refuses("controller", wrong)

		// One from before the policy is changed only as its own deployment's, or let go and nothing else.
		for name, edit := range map[string]func(*unstructured.Unstructured){
			"its controller stays": port,
			"its controller goes": func(u *unstructured.Unstructured) {
				u.SetOwnerReferences(nil)
				port(u)
			},
		} {
			Expect(update(stray, edit)).To(MatchError(ContainSubstring("a pool's controller")), name)
		}
		Expect(update(stray, owned("stray", "InferenceDeployment", own))).To(Succeed())
		Expect(update(stray, func(u *unstructured.Unstructured) { u.SetOwnerReferences(nil) })).To(Succeed())

		// While a finalizer holds it in deletion, it serves on, and is judged on.
		Expect(admin.Delete(ctx, good)).To(Succeed())
		Expect(admin.Get(ctx, client.ObjectKeyFromObject(good), good)).To(Succeed())
		Expect(update(good, selector(map[string]string{"app": "x"}))).To(MatchError(ContainSubstring("spec.selector")))
		refuses("controller", wrong)
		good.SetFinalizers(nil)
		Expect(admin.Update(ctx, good)).To(Succeed())
	})

	It("admits the pool the operator makes, repairs and removes for its own tenant", func() {
		infd := delegatedInfD(tenantA, "chat", delegatedMode)
		Expect(admin.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		r := &InferenceDeploymentReconciler{Client: admin, Scheme: sch}
		again := func() {
			GinkgoHelper()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		again()
		stored := newInferencePool()
		Expect(admin.Get(ctx, key, stored)).To(Succeed())
		// The API server only defaults targetPorts here; the operator's next look has to be admitted as well.
		Expect(unstructured.SetNestedSlice(stored.Object, []any{map[string]any{"number": int64(1)}}, "spec", "targetPorts")).To(Succeed())
		Expect(admin.Update(ctx, stored)).To(Succeed())
		again()
		Expect(admin.Get(ctx, key, stored)).To(Succeed())
		ports, _, _ := unstructured.NestedSlice(stored.Object, "spec", "targetPorts")
		Expect(ports).To(Equal([]any{map[string]any{"number": int64(8090)}}))

		// Deleting the deployment with --cascade=orphan has the garbage collector take the owner off, and a refusal there would hold the deployment forever.
		stored.SetOwnerReferences(nil)
		Expect(admin.Update(ctx, stored)).To(Succeed())
		// A finalizer holds it in deletion, and taking that off lets it go.
		stored.SetFinalizers([]string{"example.com/hold"})
		Expect(admin.Update(ctx, stored)).To(Succeed())
		Expect(admin.Delete(ctx, stored)).To(Succeed())
		Expect(admin.Get(ctx, key, stored)).To(Succeed())
		stored.SetFinalizers(nil)
		Expect(admin.Update(ctx, stored)).To(Succeed())
		Expect(apierrors.IsNotFound(admin.Get(ctx, key, stored))).To(BeTrue())
	})
})

// ownerOf is the reference the operator puts on what it renders for infd.
func ownerOf(infd *platformv1.InferenceDeployment) []metav1.OwnerReference {
	return []metav1.OwnerReference{*metav1.NewControllerRef(infd, platformv1.GroupVersion.WithKind("InferenceDeployment"))}
}
