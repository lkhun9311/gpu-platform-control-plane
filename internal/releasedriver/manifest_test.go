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

package releasedriver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// documents reads the objects of one kind out of a manifest.
func documents[T any](t *testing.T, kind string, path ...string) []T {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(path...))
	if err != nil {
		t.Fatal(err)
	}
	var out []T
	for doc := range strings.SplitSeq(string(raw), "\n---\n") {
		var meta metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatal(err)
		}
		if meta.Kind != kind {
			continue
		}
		var o T
		if err := yaml.UnmarshalStrict([]byte(doc), &o); err != nil {
			t.Fatal(err)
		}
		out = append(out, o)
	}
	return out
}

// The driver writes what admission holds for the release identity, so it has to run as that identity and its rights have to go to it alone.
func TestTheDriverRunsAsTheIdentityThePolicyNames(t *testing.T) {
	var writer []rbacv1.Subject
	for _, b := range documents[rbacv1.ClusterRoleBinding](t, "ClusterRoleBinding", "..", "..", "config", "policy", "release-owned-fields.yaml") {
		if b.Name == "inferencedeployment-release-writer" {
			writer = b.Subjects
		}
	}
	if len(writer) != 1 || writer[0].Kind != rbacv1.ServiceAccountKind {
		t.Fatalf("the policy names %v as the release identity, and one ServiceAccount was expected", writer)
	}
	manifest := []string{"..", "..", "config", "release-steps", "driver.yaml"}
	deployments := documents[appsv1.Deployment](t, "Deployment", manifest...)
	if len(deployments) != 1 {
		t.Fatalf("%d Deployments in the driver's manifest", len(deployments))
	}
	d := deployments[0]
	if d.Spec.Template.Spec.ServiceAccountName != writer[0].Name || d.Namespace != writer[0].Namespace {
		t.Errorf("the driver runs as %s/%s, and the policy lets %s/%s write the weight", d.Namespace, d.Spec.Template.Spec.ServiceAccountName, writer[0].Namespace, writer[0].Name)
	}
	bound := 0
	for _, subjects := range append(
		func() (out [][]rbacv1.Subject) {
			for _, b := range documents[rbacv1.ClusterRoleBinding](t, "ClusterRoleBinding", manifest...) {
				out = append(out, b.Subjects)
			}
			return out
		}(),
		func() (out [][]rbacv1.Subject) {
			for _, b := range documents[rbacv1.RoleBinding](t, "RoleBinding", manifest...) {
				out = append(out, b.Subjects)
			}
			return out
		}()...) {
		bound++
		if len(subjects) != 1 || subjects[0] != writer[0] {
			t.Errorf("a binding of the driver's rights names %v, and only the release identity %v was expected", subjects, writer[0])
		}
	}
	if bound != 2 {
		t.Errorf("%d bindings in the driver's manifest, want the two this test reads", bound)
	}
	// The tenants' gateway keys are mounted, so that no rule on Secrets is needed to read them.
	for _, r := range documents[rbacv1.ClusterRole](t, "ClusterRole", manifest...) {
		for _, rule := range r.Rules {
			if strings.Contains(strings.Join(rule.Resources, ","), "secrets") || strings.Contains(strings.Join(rule.Verbs, ","), "*") {
				t.Errorf("the driver's ClusterRole holds the rule %v", rule)
			}
		}
	}
}
