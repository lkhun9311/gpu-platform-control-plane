package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/featurematrix"
)

// The page's refusals are computed from the CRD file in this process, and a rule could be read differently there.
// So every pair is also sent to a real API server, which has to give the same answer with the same words.
var _ = Describe("feature compatibility", func() {
	It("refuses every pair of features the compatibility page calls refused, and creates the others", func() {
		ctx := context.Background()
		const ns = "feature-matrix"
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{Name: ns}))).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.DeleteAllOf(ctx, &platformv1.InferenceDeployment{}, client.InNamespace(ns))).To(Succeed())
		})
		root := filepath.Join("..", "..")
		crd, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(featurematrix.CRDPath)))
		Expect(err).NotTo(HaveOccurred())
		pairs, err := featurematrix.Build(root, crd)
		Expect(err).NotTo(HaveOccurred())
		refused := 0
		for i, p := range pairs {
			if p.A.Field == p.B.Field {
				continue
			}
			u := &unstructured.Unstructured{Object: featurematrix.Object(fmt.Sprintf("pair-%d", i), p.A, p.B)}
			u.SetNamespace(ns)
			err := k8sClient.Create(ctx, u)
			if p.Status != featurematrix.RefusedByCRD {
				Expect(err).NotTo(HaveOccurred(), "%s with %s", p.A.Name, p.B.Name)
				continue
			}
			refused++
			Expect(err).To(HaveOccurred(), "%s with %s was created", p.A.Name, p.B.Name)
			Expect(err.Error()).To(ContainSubstring(p.Why), "%s with %s", p.A.Name, p.B.Name)
		}
		// A page that calls nothing refused would pass the loop without sending one refused pair.
		Expect(refused).To(BeNumerically(">", 10))
	})
})
