package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// What the specs that hold config/policy against a real API server share.

// applyManifest stores every object of a file, as c's identity.
func applyManifest(ctx context.Context, c client.Client, path string) {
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
		Expect(c.Create(ctx, u)).To(Succeed(), "%s %s of %s", u.GetKind(), u.GetName(), path)
	}
}

// applyPolicies stores everything in config/policy.
// It reads the directory and names no file, so on a tree without the policy under test a spec fails on what is admitted.
func applyPolicies(ctx context.Context, c client.Client) {
	GinkgoHelper()
	policies, err := filepath.Glob(filepath.Join("..", "..", "config", "policy", "*.yaml"))
	Expect(err).NotTo(HaveOccurred())
	Expect(policies).NotTo(BeEmpty())
	for _, p := range policies {
		applyManifest(ctx, c, p)
	}
}
