/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
)

// Who may write the weight and the record of a release in steps, asked of the apiserver the other release fields are asked of.
//
// The weight decides how many requests a candidate gets and the record decides the next weight.
// Both are therefore held like what the object serves: on an object handed to the release API nobody else writes them.
// The design is docs/superpowers/specs/2026-12-29-weighted-release-steps-design.md.

func wantStepRefusal(t *testing.T, err error, what, key string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s was admitted", what)
		return
	}
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "'"+releasePolicy+"'") {
		t.Errorf("%s: want a refusal by the policy, got %v", what, err)
		return
	}
	// The refusal names the annotation and the command that writes it.
	for _, words := range []string{key, "platformctl release-steps"} {
		if !strings.Contains(err.Error(), words) {
			t.Errorf("%s: the refusal does not name %q: %v", what, words, err)
		}
	}
}

func TestReleaseStepAnnotations(t *testing.T) {
	e := startReleaseEnv(t)
	const weight, record = releasesteps.WeightAnnotation, releasesteps.RecordAnnotation
	keys := map[string]string{"the weight": weight, "the record": record}
	values := map[string]string{weight: "5/0123456789abcdef/r1.1", record: `{"release":"r1"}`}
	writers := e.refusedWriters()

	t.Run("only the release identity adds, changes and removes them", func(t *testing.T) {
		bare := e.released(t, "steps-bare")
		for what, key := range keys {
			for who, writer := range writers {
				wantStepRefusal(t, e.update(writer, bare, annotated(key, values[key])), who+" adding "+what, key)
			}
			if err := e.update(e.api, bare, annotated(key, values[key])); err != nil {
				t.Errorf("the release identity adding %s: %v", what, err)
			}
		}
		carrying := bare.DeepCopy()
		for _, key := range keys {
			annotated(key, values[key])(carrying)
		}
		if err := e.api.Update(e.ctx, carrying); err != nil {
			t.Fatalf("the release identity writing both: %v", err)
		}
		for what, key := range keys {
			for how, edit := range map[string]func(*unstructured.Unstructured){
				"changing": annotated(key, strings.Replace(values[key], "r1", "r2", 1)),
				"removing": dropField("metadata", "annotations", key),
				// A weight of zero takes the candidate's traffic away, which is a rollback and nobody else's to decide.
				"emptying": annotated(key, ""),
			} {
				for who, writer := range writers {
					wantStepRefusal(t, e.update(writer, carrying, edit), who+" "+how+" "+what, key)
				}
				if err := e.update(e.api, carrying, edit); err != nil {
					t.Errorf("the release identity %s %s: %v", how, what, err)
				}
			}
		}
		// Both at once are both named.
		err := e.update(e.tenant, carrying, dropField("metadata", "annotations", weight), dropField("metadata", "annotations", record))
		wantStepRefusal(t, err, "the tenant removing both", weight)
		wantStepRefusal(t, err, "the tenant removing both", record)
		if err := e.update(e.tenant, carrying, setField(int64(2), "spec", "replicas")); err != nil {
			t.Errorf("the tenant changing the replicas beside a release in steps: %v", err)
		}
	})

	t.Run("a marked object that was never released is held as well", func(t *testing.T) {
		u := e.create(t, markedForRelease(t, "steps-never-released"))
		for what, key := range keys {
			wantStepRefusal(t, e.update(e.tenant, u, annotated(key, values[key])), "the tenant adding "+what, key)
		}
	})

	t.Run("every kind of patch is held to it", func(t *testing.T) {
		u := e.released(t, "steps-patched")
		for name, p := range map[string]client.Patch{
			"a merge patch": client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"`+weight+`":"100/0123456789abcdef/r1.1"}}}`)),
			"a JSON patch":  client.RawPatch(types.JSONPatchType, []byte(`[{"op":"add","path":"/metadata/annotations/platform.lkhun9311.github.io~1traffic-weight","value":"100/0123456789abcdef/r1.1"}]`)),
		} {
			wantStepRefusal(t, e.tenant.Patch(e.ctx, u.DeepCopy(), p, client.DryRunAll), name, weight)
		}
		o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": u.GetAPIVersion(), "kind": u.GetKind()}}
		o.SetNamespace(u.GetNamespace())
		o.SetName(u.GetName())
		annotated(weight, values[weight])(o)
		wantStepRefusal(t, e.tenant.Apply(e.ctx, client.ApplyConfigurationFromUnstructured(o), client.FieldOwner("tenant"), client.ForceOwnership, client.DryRunAll),
			"a server-side apply", weight)
	})

	t.Run("nobody creates or hands over an object that carries one", func(t *testing.T) {
		// An operator may hand over an object with the release API's record, and not one with a weight: nothing says who gave it.
		anyone := map[string]client.Client{"the tenant": e.tenant, "a platform operator": e.operator, "an administrator": e.admin}
		for what, key := range keys {
			plain := beforeRelease(t, boundaryTenant, "steps-plain-"+strings.TrimPrefix(key, "platform.lkhun9311.github.io/"))
			annotated(key, values[key])(plain)
			if err := e.tenant.Create(e.ctx, plain); err != nil {
				t.Fatalf("the tenant creating an unmarked object with %s: %v", what, err)
			}
			mark := setField("control-api", "metadata", "labels", releaseOwnerKey)
			for who, writer := range anyone {
				o := markedForRelease(t, "steps-at-create")
				annotated(key, values[key])(o)
				wantStepRefusal(t, writer.Create(e.ctx, o, client.DryRunAll), who+" creating a marked object with "+what, key)
				wantStepRefusal(t, e.update(writer, plain, mark), who+" marking an object with "+what, key)
				if err := e.update(writer, plain, mark, dropField("metadata", "annotations", key)); err != nil {
					t.Errorf("%s marking the object and taking %s off: %v", who, what, err)
				}
			}
			applied := markedForRelease(t, "steps-applied")
			annotated(key, values[key])(applied)
			wantStepRefusal(t, e.tenant.Apply(e.ctx, client.ApplyConfigurationFromUnstructured(applied), client.FieldOwner("tenant"), client.DryRunAll),
				"a server-side apply that creates a marked object with "+what, key)
		}
	})

	t.Run("an object that is not the release API's keeps its behaviour", func(t *testing.T) {
		u := e.create(t, beforeRelease(t, boundaryTenant, "steps-unmarked"))
		for what, key := range keys {
			if err := e.update(e.tenant, u, annotated(key, values[key])); err != nil {
				t.Errorf("the tenant adding %s to an unmarked object: %v", what, err)
			}
		}
	})
}

// The policy restates the two annotation keys, and a key it does not know is not protected.
func TestTheReleasePolicyKnowsBothStepAnnotations(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "policy", releasePolicy+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		Spec struct {
			Variables []struct{ Name, Expression string }
		}
	}
	for doc := range strings.SplitSeq(string(b), "\n---\n") {
		if strings.Contains(doc, "kind: ValidatingAdmissionPolicy\n") {
			if err := yaml.Unmarshal([]byte(doc), &policy); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, v := range policy.Spec.Variables {
		if v.Name != "steps" {
			continue
		}
		var held []string
		for _, m := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(v.Expression, -1) {
			held = append(held, m[1])
		}
		want := []string{releasesteps.RecordAnnotation, releasesteps.WeightAnnotation}
		slices.Sort(held)
		if !slices.Equal(held, want) {
			t.Errorf("the policy holds %v and a release in steps writes %v", held, want)
		}
		return
	}
	t.Error("the policy has no list of step annotations")
}
