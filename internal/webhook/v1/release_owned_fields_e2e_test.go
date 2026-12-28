package v1

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// Who may change what the release API owns on an InferenceDeployment, asked of a real apiserver that holds a shipped tenant bundle and everything in config/policy.
//
// The policies are read as a directory and not by name, so on a tree without the release policy these tests fail on what is admitted.
// The design is docs/superpowers/specs/2026-12-22-release-safety-design.md.

const (
	releaseOwnerKey = "platform.lkhun9311.github.io/release-owner"
	releaseKey      = "platform.lkhun9311.github.io/release"
	previousKey     = "platform.lkhun9311.github.io/previous-release"
	operationsKey   = "platform.lkhun9311.github.io/release-operations"
	releasePolicy   = "release-owned-fields"
	releaseWriter   = "inferencedeployment-release-writer"
	unmarkedNS      = "no-tenant"
)

// releaseEnv is one apiserver with one client for each writer an InferenceDeployment has.
type releaseEnv struct {
	ctx context.Context
	// admin is system:masters, which RBAC never refuses.
	admin client.Client
	// api is the release API's own ServiceAccount, with the rights hack/model-release/grpc-rehearse-kind.sh grants it.
	api client.Client
	// controller is the InferenceDeployment controller, with config/rbac/role.yaml.
	controller client.Client
	// operator administers the platform through RBAC, as an access entry on a cloud cluster does.
	operator client.Client
	// tenant signs in with the tenant's group, and named reaches the same Role by user name.
	tenant, named client.Client
	// others are the writers that are neither, by what they are.
	others map[string]client.Client
}

// refusedWriters are everyone but the release API.
func (e *releaseEnv) refusedWriters() map[string]client.Client {
	w := map[string]client.Client{
		"the tenant's group":                         e.tenant,
		"a tenant's user bound by name":              e.named,
		"a platform operator":                        e.operator,
		"an administrator that RBAC does not refuse": e.admin,
	}
	maps.Copy(w, e.others)
	return w
}

// releaseWrite is the update the control API sends for a release, as its own test recorded it.
func releaseWrite(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "services", "control-api", "src", "test", "resources", "release-write.json"))
	if err != nil {
		t.Fatalf("read the control API's recorded update: %v", err)
	}
	u := &unstructured.Unstructured{}
	if err := json.Unmarshal(b, &u.Object); err != nil {
		t.Fatalf("decode the control API's recorded update: %v", err)
	}
	return u
}

// beforeRelease is the object that update was made from, under another name.
func beforeRelease(t *testing.T, ns, name string) *unstructured.Unstructured {
	t.Helper()
	u := releaseWrite(t)
	u.Object["metadata"] = map[string]any{}
	u.SetNamespace(ns)
	u.SetName(name)
	setField("hf://example/one", "spec", "model", "storageUri")(u)
	setField(strings.Replace(image(u), "/two/", "/one/", 1), "spec", "image")(u)
	setField(strings.Repeat("a", 40), "spec", "engine", "vllm", "modelRevision")(u)
	return u
}

func markedForRelease(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	u := beforeRelease(t, boundaryTenant, name)
	u.SetLabels(map[string]string{releaseOwnerKey: "control-api"})
	return u
}

func image(u *unstructured.Unstructured) string {
	s, _, _ := unstructured.NestedString(u.Object, "spec", "image")
	return s
}

func setField(v any, path ...string) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		if err := unstructured.SetNestedField(u.Object, v, path...); err != nil {
			panic(err)
		}
	}
}

func dropField(path ...string) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) { unstructured.RemoveNestedField(u.Object, path...) }
}

func annotated(key, value string) func(*unstructured.Unstructured) {
	return setField(value, "metadata", "annotations", key)
}

func (e *releaseEnv) create(t *testing.T, u *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	if err := e.admin.Create(e.ctx, u); err != nil {
		t.Fatalf("create %s/%s as the administrator: %v", u.GetNamespace(), u.GetName(), err)
	}
	return u
}

// released is a marked object after one release by the API, in the API's own words.
func (e *releaseEnv) released(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	u := e.create(t, markedForRelease(t, name))
	sent := releaseWrite(t)
	u.Object["spec"] = sent.Object["spec"]
	u.SetAnnotations(sent.GetAnnotations())
	if err := e.api.Update(e.ctx, u); err != nil {
		t.Fatalf("the release API's own update was refused: %v", err)
	}
	return u
}

// update sends the whole object with one edit, and stores nothing, so one answer cannot change the next.
func (e *releaseEnv) update(c client.Client, u *unstructured.Unstructured, edits ...func(*unstructured.Unstructured)) error {
	o := u.DeepCopy()
	for _, edit := range edits {
		edit(o)
	}
	return c.Update(e.ctx, o, client.DryRunAll)
}

func wantReleaseRefusal(t *testing.T, err error, what, field string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s was admitted", what)
		return
	}
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "'"+releasePolicy+"'") {
		t.Errorf("%s: want a refusal by the policy, got %v", what, err)
		return
	}
	// A caller that is only told no would look for another way, so the refusal names the field and what to use.
	for _, words := range []string{field, "ModelReleaseService"} {
		if !strings.Contains(err.Error(), words) {
			t.Errorf("%s: the refusal does not name %q: %v", what, words, err)
		}
	}
}

func startReleaseEnv(t *testing.T) *releaseEnv {
	t.Helper()
	ctx, admin, cfg := startAdmissionEnvWithConfig(t)
	e := &releaseEnv{ctx: ctx, admin: admin}
	applyManifestFile(t, ctx, admin, "config", "tenants", boundaryTenant, "bundle.yaml")
	applyManifestFile(t, ctx, admin, "config", "rbac", "role.yaml")
	policies, err := filepath.Glob(filepath.Join("..", "..", "..", "config", "policy", "*.yaml"))
	if err != nil || len(policies) == 0 {
		t.Fatalf("no policies found: %v", err)
	}
	for _, p := range policies {
		if filepath.Base(p) != "kustomization.yaml" {
			applyManifestFile(t, ctx, admin, "config", "policy", filepath.Base(p))
		}
	}

	as := func(user string, groups ...string) client.Client {
		tc := rest.CopyConfig(cfg)
		tc.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: append(groups, "system:authenticated")}
		c, err := client.New(tc, client.Options{Scheme: scheme.Scheme})
		if err != nil {
			t.Fatalf("build the client of %s: %v", user, err)
		}
		return c
	}
	account := func(ns, name string) client.Client {
		return as("system:serviceaccount:"+ns+":"+name, "system:serviceaccounts", "system:serviceaccounts:"+ns)
	}
	const group = "platform.lkhun9311.github.io"
	bind := func(name, role string, subjects ...rbacv1.Subject) client.Object {
		return &rbacv1.ClusterRoleBinding{Name: name, Subjects: subjects,
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}}
	}
	for _, o := range []client.Object{
		&corev1.Namespace{Name: unmarkedNS},
		&rbacv1.ClusterRole{Name: "release-api", Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{group}, Resources: []string{"inferencedeployments"}, Verbs: []string{"get", "update"}},
		}},
		bind("release-api", "release-api", rbacv1.Subject{Kind: "ServiceAccount", Namespace: "control-api", Name: "control-api"},
			rbacv1.Subject{Kind: "ServiceAccount", Namespace: "release-two", Name: "releases"}),
		bind("controller", "manager-role", rbacv1.Subject{Kind: "ServiceAccount", Namespace: "platform", Name: "controller-manager"}),
		bind("operators", "cluster-admin", rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "platform-operators"},
			rbacv1.Subject{Kind: "ServiceAccount", Namespace: "argocd", Name: "argocd-application-controller"}),
		// The tenant's own Role for writers that carry no tenant: group.
		&rbacv1.RoleBinding{Name: "by-name", Namespace: boundaryTenant,
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "tenant"},
			Subjects: []rbacv1.Subject{
				{APIGroup: rbacv1.GroupName, Kind: "User", Name: "someone-by-name"},
				{APIGroup: rbacv1.GroupName, Kind: "User", Name: "control-api"},
				{Kind: "ServiceAccount", Namespace: boundaryTenant, Name: "control-api"},
				{Kind: "ServiceAccount", Namespace: "control-api", Name: "default"},
			}},
	} {
		if err := admin.Create(ctx, o); err != nil {
			t.Fatalf("create %T %s: %v", o, o.GetName(), err)
		}
	}
	e.api = account("control-api", "control-api")
	e.controller = account("platform", "controller-manager")
	e.operator = as("an-operator", "platform-operators")
	e.tenant = as("someone", "tenant:"+boundaryTenant)
	e.named = as("someone-by-name")
	e.others = map[string]client.Client{
		"a GitOps controller":                      account("argocd", "argocd-application-controller"),
		"a ServiceAccount of the API's name":       account(boundaryTenant, "control-api"),
		"another ServiceAccount of its namespace":  account("control-api", "default"),
		"a user called what the ServiceAccount is": as("control-api"),
		"a release API this cluster does not name": account("release-two", "releases"),
	}

	// The apiserver enforces a policy a moment after it is stored.
	// Without a refusal the tests go on and fail on what they find admitted, which says more than a timeout does.
	probe := e.create(t, markedForRelease(t, "policy-liveness-probe"))
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		err := e.update(e.tenant, probe, setField("hf://example/three", "spec", "model", "storageUri"))
		if err != nil && strings.Contains(err.Error(), "spec.model.storageUri belongs") {
			return e
		}
	}
	t.Log("the release policy refused nothing for 15s")
	return e
}

func TestReleaseOwnedFields(t *testing.T) {
	e := startReleaseEnv(t)

	// By the field the refusal must name.
	edits := []struct {
		name, field string
		edit        func(*unstructured.Unstructured)
	}{
		{"the model", "spec.model.storageUri", setField("hf://example/three", "spec", "model", "storageUri")},
		{"the image", "spec.image", func(u *unstructured.Unstructured) {
			setField(strings.Replace(image(u), "/two/", "/three/", 1), "spec", "image")(u)
		}},
		{"the model revision", "spec.engine.vllm.modelRevision", setField(strings.Repeat("c", 40), "spec", "engine", "vllm", "modelRevision")},
		{"the engine with its revision", "spec.engine.vllm.modelRevision", dropField("spec", "engine")},
		{"the release record", releaseKey, annotated(releaseKey, `{"id":"r9"}`)},
		{"the rollback target", previousKey, annotated(previousKey, `{"id":"r9"}`)},
		{"the operations", operationsKey, annotated(operationsKey, `{"operations":[]}`)},
		{"the release record's absence", releaseKey, dropField("metadata", "annotations", releaseKey)},
		{"the rollback target's absence", previousKey, dropField("metadata", "annotations", previousKey)},
		{"the operations' absence", operationsKey, dropField("metadata", "annotations", operationsKey)},
	}

	t.Run("only the release API changes what it owns", func(t *testing.T) {
		u := e.released(t, "owned")
		for _, c := range edits {
			for who, writer := range e.refusedWriters() {
				wantReleaseRefusal(t, e.update(writer, u, c.edit), who+" changing "+c.name, c.field)
			}
			if err := e.update(e.api, u, c.edit); err != nil {
				t.Errorf("the release API changing %s: %v", c.name, err)
			}
		}
	})

	// The digest says which files the address may name, so changing it beside a release serves another model as that release.
	t.Run("the digest of a downloaded model is held as its address is", func(t *testing.T) {
		const field = "spec.model.manifestSHA256"
		digest := func(c string) func(*unstructured.Unstructured) {
			return setField(strings.Repeat(c, 64), "spec", "model", "manifestSHA256")
		}
		stored := func(name string, edits ...func(*unstructured.Unstructured)) *unstructured.Unstructured {
			u := markedForRelease(t, name)
			dropField("spec", "engine")(u)
			setField("s3://models/"+boundaryTenant+"/chat/r1", "spec", "model", "storageUri")(u)
			for _, edit := range edits {
				edit(u)
			}
			return e.create(t, u)
		}
		pinned, plain := stored("pinned", digest("a")), stored("not-pinned")
		for what, c := range map[string]struct {
			of   *unstructured.Unstructured
			edit func(*unstructured.Unstructured)
		}{
			"changing the digest":   {pinned, digest("b")},
			"taking the digest off": {pinned, dropField("spec", "model", "manifestSHA256")},
			"adding a digest":       {plain, digest("a")},
		} {
			for who, writer := range e.refusedWriters() {
				wantReleaseRefusal(t, e.update(writer, c.of, c.edit), who+" "+what, field)
			}
			if err := e.update(e.api, c.of, c.edit); err != nil {
				t.Errorf("the release API %s: %v", what, err)
			}
		}
		if err := e.update(e.tenant, pinned, setField(int64(2), "spec", "replicas")); err != nil {
			t.Errorf("the tenant changing the replicas beside a digest: %v", err)
		}
	})

	// Triton's revision lives in a block of its own, and a release writes it there.
	t.Run("the revision of a Triton engine is held as vLLM's is", func(t *testing.T) {
		const field = "spec.engine.triton.modelRevision"
		revision := func(c string) func(*unstructured.Unstructured) {
			return setField(strings.Repeat(c, 40), "spec", "engine", "triton", "modelRevision")
		}
		u := markedForRelease(t, "on-triton")
		setField(platformv1.TritonV2610Image, "spec", "image")(u)
		setField(map[string]any{"triton": map[string]any{"profile": platformv1.TritonProfile2610VLLMA10G,
			"modelRevision": strings.Repeat("a", 40), "defaultMaxTokens": int64(1024)}}, "spec", "engine")(u)
		e.create(t, u)
		for who, writer := range e.refusedWriters() {
			wantReleaseRefusal(t, e.update(writer, u, revision("b")), who+" changing a Triton revision", field)
			wantReleaseRefusal(t, e.update(writer, u, dropField("spec", "engine")), who+" taking the Triton engine off", field)
		}
		if err := e.update(e.api, u, revision("b")); err != nil {
			t.Errorf("the release API changing a Triton revision: %v", err)
		}
		if err := e.update(e.tenant, u, setField(int64(512), "spec", "engine", "triton", "defaultMaxTokens")); err != nil {
			t.Errorf("the tenant changing the default answer length beside a revision: %v", err)
		}
	})

	t.Run("a refusal covers a marked object that was never released", func(t *testing.T) {
		u := e.create(t, markedForRelease(t, "never-released"))
		wantReleaseRefusal(t, e.update(e.tenant, u, edits[0].edit), "changing the first model", "spec.model.storageUri")
		wantReleaseRefusal(t, e.update(e.tenant, u, annotated(previousKey, `{"id":"r0"}`)), "adding a rollback target", previousKey)
	})

	t.Run("every kind of patch is held to it", func(t *testing.T) {
		u := e.released(t, "patched")
		for name, p := range map[string]client.Patch{
			"a merge patch": client.RawPatch(types.MergePatchType, []byte(`{"spec":{"model":{"storageUri":"hf://example/three"}}}`)),
			"a JSON patch":  client.RawPatch(types.JSONPatchType, []byte(`[{"op":"replace","path":"/spec/model/storageUri","value":"hf://example/three"}]`)),
		} {
			wantReleaseRefusal(t, e.tenant.Patch(e.ctx, u.DeepCopy(), p, client.DryRunAll), name, "spec.model.storageUri")
		}
		// Forced, because without it the apiserver may answer with a conflict before admission is asked.
		apply := func(edits ...func(*unstructured.Unstructured)) error {
			o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": u.GetAPIVersion(), "kind": u.GetKind(), "spec": map[string]any{}}}
			o.SetNamespace(u.GetNamespace())
			o.SetName(u.GetName())
			for _, edit := range edits {
				edit(o)
			}
			return e.tenant.Apply(e.ctx, client.ApplyConfigurationFromUnstructured(o), client.FieldOwner("tenant"), client.ForceOwnership, client.DryRunAll)
		}
		wantReleaseRefusal(t, apply(setField("hf://example/three", "spec", "model", "storageUri")), "a server-side apply", "spec.model.storageUri")
		if err := apply(setField("Surge", "spec", "engine", "rollout")); err != nil {
			t.Errorf("a server-side apply that leaves the release API's fields out: %v", err)
		}
	})

	t.Run("a server-side apply that creates the object is a create", func(t *testing.T) {
		o := markedForRelease(t, "applied")
		annotated(releaseKey, `{"id":"r0"}`)(o)
		apply := func() error {
			return e.tenant.Apply(e.ctx, client.ApplyConfigurationFromUnstructured(o.DeepCopy()), client.FieldOwner("tenant"), client.DryRunAll)
		}
		wantReleaseRefusal(t, apply(), "applying a new object with a release record", releaseOwnerKey)
		dropField("metadata", "annotations")(o)
		if err := apply(); err != nil {
			t.Errorf("applying a new marked object: %v", err)
		}
	})

	t.Run("the rest of the object stays the tenant's", func(t *testing.T) {
		u := e.released(t, "the-rest")
		for name, edit := range map[string]func(*unstructured.Unstructured){
			"a label":            setField("x", "metadata", "labels", "example.com/team"),
			"an annotation":      annotated("example.com/note", "x"),
			"the replicas":       setField(int64(2), "spec", "replicas"),
			"the engine rollout": setField("Surge", "spec", "engine", "rollout"),
			"the route's name":   setField("chat-2", "spec", "model", "name"),
		} {
			if err := e.update(e.tenant, u, edit); err != nil {
				t.Errorf("the tenant changing %s: %v", name, err)
			}
		}
	})

	t.Run("the label is taken off by an operator only", func(t *testing.T) {
		u := e.released(t, "label")
		writers := e.refusedWriters()
		// These hold every verb, so the platform's own RBAC names them as operators.
		allowed := []string{"a platform operator", "an administrator that RBAC does not refuse", "a GitOps controller"}
		writers["the release API"] = e.api
		for who, c := range writers {
			for how, edit := range map[string]func(*unstructured.Unstructured){
				"removing": dropField("metadata", "labels", releaseOwnerKey),
				"changing": setField("someone-else", "metadata", "labels", releaseOwnerKey),
			} {
				err := e.update(c, u, edit)
				if !slices.Contains(allowed, who) {
					wantReleaseRefusal(t, err, who+" "+how+" the label", releaseOwnerKey)
				} else if err != nil {
					t.Errorf("%s %s the label: %v", who, how, err)
				}
			}
		}
		// The two steps stay two requests, so the audit log of the apiserver shows the releases being taken back.
		wantReleaseRefusal(t, e.update(e.operator, u, dropField("metadata", "labels", releaseOwnerKey), edits[0].edit),
			"an operator taking the label off and changing the model at once", "spec.model.storageUri")
	})

	t.Run("an operator takes the releases back in an incident and returns them", func(t *testing.T) {
		u := e.released(t, "incident")
		for _, step := range []struct {
			what string
			edit func(*unstructured.Unstructured)
		}{
			{"taking the label off", dropField("metadata", "labels", releaseOwnerKey)},
			{"changing the model", edits[0].edit},
			{"setting the label again", setField("control-api", "metadata", "labels", releaseOwnerKey)},
		} {
			step.edit(u)
			if err := e.operator.Update(e.ctx, u); err != nil {
				t.Fatalf("an operator %s: %v", step.what, err)
			}
		}
		wantReleaseRefusal(t, e.update(e.operator, u, setField("hf://example/four", "spec", "model", "storageUri")), "an operator after the return", "spec.model.storageUri")
	})

	t.Run("a tenant hands over an object with no release record", func(t *testing.T) {
		u := e.create(t, beforeRelease(t, boundaryTenant, "hand-over"))
		mark := setField("control-api", "metadata", "labels", releaseOwnerKey)
		if err := e.update(e.tenant, u, mark, edits[0].edit); err != nil {
			t.Errorf("the tenant setting the label on its object: %v", err)
		}
		if err := e.tenant.Create(e.ctx, markedForRelease(t, "marked-at-create"), client.DryRunAll); err != nil {
			t.Errorf("the tenant creating a marked object: %v", err)
		}
		for _, key := range []string{releaseKey, previousKey, operationsKey} {
			wantReleaseRefusal(t, e.update(e.tenant, u, mark, annotated(key, "{}")), "the tenant marking an object with "+key, releaseOwnerKey)
			o := markedForRelease(t, "record-at-create")
			annotated(key, "{}")(o)
			wantReleaseRefusal(t, e.tenant.Create(e.ctx, o.DeepCopy(), client.DryRunAll), "the tenant creating a marked object with "+key, releaseOwnerKey)
			if err := e.operator.Create(e.ctx, o, client.DryRunAll); err != nil {
				t.Errorf("an operator creating a marked object with %s: %v", key, err)
			}
			if err := e.update(e.operator, u, mark, annotated(key, "{}")); err != nil {
				t.Errorf("an operator marking an object with %s: %v", key, err)
			}
		}
	})

	t.Run("an object that is not the release API's keeps its behaviour", func(t *testing.T) {
		all := func(u *unstructured.Unstructured) {
			setField("hf://example/three", "spec", "model", "storageUri")(u)
			setField(strings.Replace(image(u), "/one/", "/three/", 1), "spec", "image")(u)
			setField(strings.Repeat("c", 40), "spec", "engine", "vllm", "modelRevision")(u)
			for _, key := range []string{releaseKey, previousKey, operationsKey} {
				annotated(key, "{}")(u)
			}
		}
		unmarked := e.create(t, beforeRelease(t, boundaryTenant, "unmarked"))
		other := beforeRelease(t, boundaryTenant, "another-owner")
		other.SetLabels(map[string]string{releaseOwnerKey: "another"})
		e.create(t, other)
		for who, c := range map[string]client.Client{"the tenant": e.tenant, "a GitOps controller": e.others["a GitOps controller"], "an administrator": e.admin} {
			if err := e.update(c, unmarked, all); err != nil {
				t.Errorf("%s changing an unmarked object: %v", who, err)
			}
			if err := e.update(c, other, all); err != nil {
				t.Errorf("%s changing an object with another release owner: %v", who, err)
			}
		}
		if err := e.update(e.tenant, other, setField("control-api", "metadata", "labels", releaseOwnerKey), edits[0].edit); err != nil {
			t.Errorf("the tenant moving an object from another release owner to this one: %v", err)
		}
	})

	// A platform administrator releases in any namespace (ModelReleaseGrpcTest), so the record and the fields there are as much the API's.
	t.Run("a marked object outside a tenant's namespace is held as well", func(t *testing.T) {
		outside := beforeRelease(t, unmarkedNS, "outside")
		// The edits above are made of a released object, whose image is another one.
		setField(strings.Replace(image(outside), "/one/", "/two/", 1), "spec", "image")(outside)
		plain := e.create(t, outside.DeepCopy())
		outside.SetName("outside-marked")
		outside.SetLabels(map[string]string{releaseOwnerKey: "control-api"})
		e.create(t, outside)
		for _, c := range edits[:3] {
			wantReleaseRefusal(t, e.update(e.operator, outside, c.edit), "an operator changing "+c.name+" outside a tenant's namespace", c.field)
			if err := e.update(e.api, outside, c.edit); err != nil {
				t.Errorf("the release API changing %s outside a tenant's namespace: %v", c.name, err)
			}
		}
		if err := e.update(e.operator, plain, edits[0].edit); err != nil {
			t.Errorf("an unmarked object outside a tenant's namespace: %v", err)
		}
	})

	t.Run("the controller writes the status and nothing else", func(t *testing.T) {
		u := e.released(t, "status")
		o := u.DeepCopy()
		setField("Ready", "status", "phase")(o)
		edits[0].edit(o)
		annotated(releaseKey, `{"id":"r9"}`)(o)
		dropField("metadata", "labels", releaseOwnerKey)(o)
		if err := e.controller.Status().Update(e.ctx, o); err != nil {
			t.Fatalf("the controller writing the status of a marked object: %v", err)
		}
		got := u.DeepCopy()
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(u), got); err != nil {
			t.Fatal(err)
		}
		phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
		uri, _, _ := unstructured.NestedString(got.Object, "spec", "model", "storageUri")
		if phase != "Ready" || uri != "hf://example/two" || got.GetAnnotations()[releaseKey] != u.GetAnnotations()[releaseKey] ||
			got.GetLabels()[releaseOwnerKey] != "control-api" {
			t.Errorf("a status write left phase %q, model %q, labels %v", phase, uri, got.GetLabels())
		}
		// There is no scale subresource, so replicas change through the object itself, which the rest of these tests cover.
		if err := e.admin.SubResource("scale").Get(e.ctx, u, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "autoscaling/v1", "kind": "Scale"}}); !apierrors.IsNotFound(err) {
			t.Errorf("reading a scale subresource: want NotFound, got %v", err)
		}
	})

	t.Run("a deleted object lets go, and its name starts without a history", func(t *testing.T) {
		u := e.released(t, "recreated")
		u.SetFinalizers([]string{"example.com/hold"})
		if err := e.admin.Update(e.ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := e.tenant.Delete(e.ctx, u); err != nil {
			t.Fatalf("the tenant deleting its marked object: %v", err)
		}
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(u), u); err != nil {
			t.Fatal(err)
		}
		u.SetFinalizers(nil)
		if err := e.tenant.Update(e.ctx, u); err != nil {
			t.Fatalf("taking the last finalizer off a marked object: %v", err)
		}
		next := markedForRelease(t, "recreated")
		next.SetAnnotations(u.GetAnnotations())
		wantReleaseRefusal(t, e.tenant.Create(e.ctx, next.DeepCopy()), "recreating the object with the old one's record", releaseOwnerKey)
		next.SetAnnotations(nil)
		if err := e.tenant.Create(e.ctx, next); err != nil {
			t.Fatalf("recreating the object without a record: %v", err)
		}
		if next.GetUID() == u.GetUID() {
			t.Error("the new object has the old one's UID, by which the release API tells them apart")
		}
	})

	// Last, because it changes who the release API is.
	t.Run("the binding alone says who the release API is", func(t *testing.T) {
		u := e.released(t, "named")
		plain := e.create(t, beforeRelease(t, boundaryTenant, "plain"))
		other := beforeRelease(t, boundaryTenant, "other")
		other.SetLabels(map[string]string{releaseOwnerKey: "another"})
		e.create(t, other)
		second := e.others["a release API this cluster does not name"]
		until := func(what string, ok func() error) {
			t.Helper()
			var err error
			for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
				if err = ok(); err == nil {
					return
				}
			}
			t.Errorf("%s: %v", what, err)
		}
		binding := &rbacv1.ClusterRoleBinding{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Name: releaseWriter}, binding); err != nil {
			t.Fatalf("read the binding: %v", err)
		}
		binding.Subjects = []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "release-two", Name: "releases"}}
		if err := e.admin.Update(e.ctx, binding); err != nil {
			t.Fatal(err)
		}
		until("the ServiceAccount the binding now names", func() error { return e.update(second, u, edits[0].edit) })
		wantReleaseRefusal(t, e.update(e.api, u, edits[0].edit), "the ServiceAccount the binding no longer names", "spec.model.storageUri")

		if err := e.admin.Delete(e.ctx, binding); err != nil {
			t.Fatal(err)
		}
		var err error
		until("without the binding, a marked object", func() error {
			if err = e.update(second, u, edits[0].edit); err == nil {
				return context.DeadlineExceeded
			}
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), releasePolicy) {
			t.Errorf("without the binding: want the policy's refusal, got %v", err)
		}
		for _, o := range []*unstructured.Unstructured{plain, other} {
			if err := e.update(e.tenant, o, edits[0].edit); err != nil {
				t.Errorf("without the binding, an object that is not the release API's: %v", err)
			}
		}
	})
}

// The policy restates the annotation keys and the label the control API writes, and a key it does not know is not protected.
func TestTheReleasePolicyKnowsEveryKeyTheControlAPIWrites(t *testing.T) {
	read := func(rel ...string) string {
		b, err := os.ReadFile(filepath.Join(append([]string{"..", "..", ".."}, rel...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	source := read("services", "control-api", "src", "main", "kotlin", "io", "github", "lkhun9311", "gpuaas", "controlapi", "release", "kubernetes", "KubernetesInferenceDeployments.kt")
	var written []string
	for _, m := range regexp.MustCompile(`const val \w*ANNOTATION = "\$PLATFORM_GROUP/([a-z-]+)"`).FindAllStringSubmatch(source, -1) {
		written = append(written, "platform.lkhun9311.github.io/"+m[1])
	}
	recorded := releaseWrite(t)
	for key := range recorded.GetAnnotations() {
		if !slices.Contains(written, key) {
			t.Errorf("the recorded update writes %s, which the source does not declare", key)
		}
	}
	var policy struct {
		Spec struct {
			Variables []struct{ Name, Expression string }
		}
	}
	for doc := range strings.SplitSeq(read("config", "policy", releasePolicy+".yaml"), "\n---\n") {
		if strings.Contains(doc, "kind: ValidatingAdmissionPolicy\n") {
			if err := yaml.Unmarshal([]byte(doc), &policy); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, v := range policy.Spec.Variables {
		if v.Name != "records" {
			continue
		}
		var held []string
		for _, m := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(v.Expression, -1) {
			held = append(held, m[1])
		}
		slices.Sort(held)
		slices.Sort(written)
		if len(written) == 0 || !slices.Equal(held, written) {
			t.Errorf("the policy holds %v and the control API writes %v", held, written)
		}
		return
	}
	t.Error("the policy has no list of records")
}
