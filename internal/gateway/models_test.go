package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// A model picker offers what this route lists, so the list must hold what the key's tenant can call and nothing of another's.
var _ = Describe("the model list", func() {
	const otherKey, otherTenant, noPolicyKey = "k-other", "team-other", "k-no-policy"
	born := time.Unix(1700000000, 0)

	server := func(targetNamespace string) *Server {
		conflicted := newInfD("conflicted", testTenantNS, "conflicted-model", 8000, born)
		conflicted.Status.Conditions = []metav1.Condition{{
			Type: platformv1.ConditionAvailable, Status: metav1.ConditionFalse, Reason: platformv1.ReasonServiceConflict,
		}}
		return &Server{Namespace: testGatewayNS, APIKeySecret: testSecret, Client: newRouterClient(
			&corev1.Secret{Name: testSecret, Namespace: testGatewayNS, Data: map[string][]byte{
				testKey: []byte(testTenant), otherKey: []byte(otherTenant), noPolicyKey: []byte("team-none"),
			}},
			&platformv1.GPUQuotaPolicy{Name: "p1", Spec: platformv1.GPUQuotaPolicySpec{Tenant: testTenant, TargetNamespace: targetNamespace}},
			&platformv1.GPUQuotaPolicy{Name: "p2", Spec: platformv1.GPUQuotaPolicySpec{Tenant: otherTenant, TargetNamespace: "other-ns"}},
			newInfD("b-new", testTenantNS, "model-b", 8000, born.Add(time.Hour)),
			newInfD("b-old", testTenantNS, "model-b", 8000, born),
			newInfD("a", testTenantNS, "model-a", 8000, born),
			newInfD("theirs", "other-ns", "model-of-other", 8000, born),
			newInfD("unnamed", testTenantNS, "", 8000, born),
			conflicted,
		)}
	}
	list := func(s *Server, key string) (int, modelList) {
		r := httptest.NewRequest(http.MethodGet, ModelsPath, nil)
		r.Header.Set("Authorization", "Bearer "+key)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		var l modelList
		Expect(json.Unmarshal(rr.Body.Bytes(), &l)).To(Succeed())
		return rr.Code, l
	}

	// Mutations that turn this red: offer each name without resolving it, or offer the empty one.
	It("lists each model of the key's tenant once, and none it would be refused for", func() {
		s := server(testTenantNS)
		code, l := list(s, testKey)
		Expect(code).To(Equal(http.StatusOK))
		Expect(l.Object).To(Equal("list"))
		Expect(l.Data).To(Equal([]modelItem{
			{ID: "model-a", Object: "model", OwnedBy: testTenant},
			{ID: "model-b", Object: "model", OwnedBy: testTenant},
		}))
		_, l = list(s, otherKey)
		Expect(l.Data).To(Equal([]modelItem{{ID: "model-of-other", Object: "model", OwnedBy: otherTenant}}))
	})

	// Mutation that turns this red: the same, because an empty namespace lists every tenant's deployments.
	It("lists nothing for a policy that names no namespace", func() {
		code, l := list(server(""), testKey)
		Expect(code).To(Equal(http.StatusOK))
		Expect(l.Data).To(BeEmpty())
		Expect(l.Data).NotTo(BeNil())
	})

	// Mutation that turns this red: skip the singleGatewayFeature check.
	It("leaves out a model that the shared rate limit store makes every chat refuse, and offers it under the memory store", func() {
		s := server(testTenantNS)
		var a platformv1.InferenceDeployment
		Expect(s.Client.Get(GinkgoT().Context(), client.ObjectKey{Namespace: testTenantNS, Name: "a"}, &a)).To(Succeed())
		a.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyPrefixAffinity}
		Expect(s.Client.Update(GinkgoT().Context(), &a)).To(Succeed())
		ids := func() (out []string) {
			_, l := list(s, testKey)
			for _, m := range l.Data {
				out = append(out, m.ID)
			}
			return out
		}
		Expect(ids()).To(Equal([]string{"model-a", "model-b"}))
		s.sharedStore = true
		Expect(ids()).To(Equal([]string{"model-b"}))
	})

	It("refuses an unknown key and a tenant without a policy", func() {
		code, _ := list(server(testTenantNS), "no-such-key")
		Expect(code).To(Equal(http.StatusUnauthorized))
		code, _ = list(server(testTenantNS), noPolicyKey)
		Expect(code).To(Equal(http.StatusForbidden))
	})
})
