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

package controller

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/sets"
)

// operatorRights is every right of the manager's ClusterRole, as "group/resource[name]", with the calls that use it.
//
// It is an allowlist: a right added to a marker or to the role fails here until it is added with the call that needs it.
// A read through the manager's cache needs get, list and watch, and a read through the API reader needs only the one verb.
var operatorRights = map[string]string{
	// Watched by two controllers, read past the cache before a refusal, and labelled for enforcement.
	"/namespaces": "get list patch watch",
	// Watched and tainted; the restart barrier reads one past the cache.
	"/nodes": "get list patch watch",
	// The training webhook checks the checkpoint claim.
	"/persistentvolumeclaims": "get",
	// Listed past the cache everywhere, and the restart lifecycle removes its own finalizer.
	"/pods":           "list patch",
	"/pods/eviction":  "create",
	"/resourcequotas": "create delete get list update watch",
	"/services":       "create delete get list update watch",
	// The endpoint picker's account, read live.
	"/serviceaccounts": "create delete get update",
	// Patched by the GPU fault response and by the KServe takeover.
	"apps/deployments": "create delete get list patch update watch",
	"apps/replicasets": "get list",
	"batch/jobs":       "create delete get list update watch",
	// The engine's certificate under mutual TLS, owned by its deployment and watched.
	"cert-manager.io/certificates": "create delete get list update watch",
	// Listed past the cache to see whether an engine of the earlier transport can still be reached.
	"discovery.k8s.io/endpointslices": "list",
	// The event recorder creates an event and patches its count.
	"events.k8s.io/events":                       "create patch",
	"inference.networking.k8s.io/inferencepools": "create delete get update",
	"kueue.x-k8s.io/clusterqueues":               "create delete get list update watch",
	"kueue.x-k8s.io/localqueues":                 "create delete get list update watch",
	"kueue.x-k8s.io/resourceflavors":             "get list watch", // Read only: the flavors say which GPU classes exist.
	"kueue.x-k8s.io/workloads":                   "get list patch watch",
	// An update of the object is its finalizer, and an update of finalizers is what a blocking owner reference needs.
	"platform.lkhun9311.github.io/gpuquotapolicies":                "get list update watch",
	"platform.lkhun9311.github.io/gpuquotapolicies/finalizers":     "update",
	"platform.lkhun9311.github.io/gpuquotapolicies/status":         "update",
	"platform.lkhun9311.github.io/inferencedeployments":            "get list watch",
	"platform.lkhun9311.github.io/inferencedeployments/finalizers": "update",
	"platform.lkhun9311.github.io/inferencedeployments/status":     "update",
	"platform.lkhun9311.github.io/mltrainingjobs":                  "get list update watch",
	"platform.lkhun9311.github.io/mltrainingjobs/finalizers":       "update",
	"platform.lkhun9311.github.io/mltrainingjobs/status":           "update",
	// The provisioner creates and deletes one per GPU node, and the fault response patches its annotations.
	"platform.lkhun9311.github.io/nodehealths":         "create delete get list patch update watch",
	"platform.lkhun9311.github.io/nodehealths/status":  "update",
	"platform.lkhun9311.github.io/workloadruns":        "get list watch",
	"platform.lkhun9311.github.io/workloadruns/status": "update",
	// The endpoint picker's binding, to one role by name.
	"rbac.authorization.k8s.io/clusterroles[gpu-platform-control-plane-endpoint-picker]": "bind",
	"rbac.authorization.k8s.io/rolebindings":                                             "create delete get update",
	"serving.kserve.io/inferenceservices":                                                "create get list patch update watch",
}

// Mutations that turn this red: any verb added to config/rbac/role.yaml or to a marker, or removed from one of them alone.
func TestTheManagersRoleIsTheAllowlist(t *testing.T) {
	want := map[string]sets.Set[string]{}
	for right, verbs := range operatorRights {
		want[right] = sets.New(strings.Fields(verbs)...)
	}

	role := map[string]sets.Set[string]{}
	for _, rule := range readRole(t, filepath.Join("..", "..", "config", "rbac", "role.yaml")).Rules {
		if len(rule.NonResourceURLs) != 0 {
			t.Errorf("the role grants URLs %v, which this test does not read", rule.NonResourceURLs)
		}
		addRights(role, rule.APIGroups, rule.Resources, rule.ResourceNames, rule.Verbs)
	}
	compareRights(t, "config/rbac/role.yaml", role, want)
	compareRights(t, "the +kubebuilder:rbac markers", markerRights(t), want)
}

func addRights(into map[string]sets.Set[string], groups, resources, names, verbs []string) {
	for _, g := range groups {
		for _, r := range resources {
			key := g + "/" + r
			if len(names) != 0 {
				key += "[" + strings.Join(names, ",") + "]"
			}
			if into[key] == nil {
				into[key] = sets.New[string]()
			}
			into[key].Insert(verbs...)
		}
	}
}

// markerRights reads the markers controller-gen reads, so a marker and the role cannot part without a run of controller-gen.
func markerRights(t *testing.T) map[string]sets.Set[string] {
	t.Helper()
	const prefix = "// +kubebuilder:rbac:"
	out := map[string]sets.Set[string]{}
	for _, dir := range []string{"cmd", "internal", "api"} {
		err := filepath.WalkDir(filepath.Join("..", "..", dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for line := range strings.Lines(string(raw)) {
				marker, ok := strings.CutPrefix(strings.TrimSpace(line), prefix)
				if !ok {
					continue
				}
				fields := map[string][]string{}
				for field := range strings.SplitSeq(marker, ",") {
					k, v, _ := strings.Cut(field, "=")
					fields[k] = strings.Split(strings.Trim(v, `"`), ";")
				}
				addRights(out, fields["groups"], fields["resources"], fields["resourceNames"], fields["verbs"])
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func compareRights(t *testing.T, source string, got, want map[string]sets.Set[string]) {
	t.Helper()
	if len(got) == 0 {
		t.Fatalf("read no rights from %s", source)
	}
	for _, right := range slices.Sorted(maps.Keys(got)) {
		if extra := got[right].Difference(want[right]); extra.Len() != 0 {
			t.Errorf("%s grants %v on %s, which operatorRights does not list", source, sets.List(extra), right)
		}
	}
	for _, right := range slices.Sorted(maps.Keys(want)) {
		if missing := want[right].Difference(got[right]); missing.Len() != 0 {
			t.Errorf("%s does not grant %v on %s, which operatorRights lists", source, sets.List(missing), right)
		}
	}
}
