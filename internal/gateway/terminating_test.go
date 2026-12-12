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

package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// A foreground delete, which is how Argo CD prunes, removes the deployment's Service before the deployment itself.
// A terminating deployment stays available as a last resort because its replacement may not be serving yet.
// Mutation that must turn these red: drop terminating deployments or leave one ahead of a non-terminating deployment.
var _ = Describe("backendsFor with a terminating deployment", func() {
	ctx := context.Background()
	now := time.Now()
	terminating := func(name string, created time.Time) *platformv1.InferenceDeployment {
		d := newInfD(name, "vision", "m", 8080, created)
		gone := metav1.NewTime(now)
		d.DeletionTimestamp = &gone
		d.Finalizers = []string{metav1.FinalizerDeleteDependents}
		return d
	}

	It("puts a terminating canary after the stable deployment", func() {
		s := &Server{Client: newRouterClient(newInfD("stable", "vision", "m", 8080, now.Add(-time.Hour)),
			terminating("canary", now))}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"stable", "canary"}))
		Expect(refs[1].Terminating).To(BeTrue())
	})

	It("moves a terminating oldest deployment behind its replacement", func() {
		s := &Server{Client: newRouterClient(terminating("old", now.Add(-time.Hour)),
			newInfD("new", "vision", "m", 8080, now))}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"new", "old"}))
	})

	// The last deployment of a model may still have draining Pods that can answer requests.
	// Mutation that must turn this red: drop terminating deployments even when nothing else serves the model.
	It("keeps routing to a terminating deployment when it is the only one", func() {
		s := &Server{Client: newRouterClient(terminating("only", now))}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"only"}))
	})

	// A starting or scaled-to-zero replacement cannot make the terminating backend expendable yet.
	// Mutation that must turn this red: drop a terminating deployment whenever any replacement exists.
	It("keeps the terminating fallback while its replacement is not ready", func() {
		replacement := newInfD("replacement", "vision", "m", 8080, now)
		replacement.Spec.Replicas = 0
		replacement.Status.ReadyReplicas = 0
		s := &Server{Client: newRouterClient(terminating("old", now.Add(-time.Hour)), replacement)}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"replacement", "old"}))
		Expect(refs[1].Terminating).To(BeTrue())
	})

	// Mutation that must turn this red: let LeastQueue choose across the terminating backend.
	It("applies LeastQueue across only the live backends", func() {
		liveA := routeRef("live-a", platformv1.RoutingPolicyLeastQueue)
		liveB := routeRef("live-b", platformv1.RoutingPolicyLeastQueue)
		terminating := routeRef("terminating", platformv1.RoutingPolicyLeastQueue)
		terminating.Terminating = true
		s := &Server{}
		chosen := map[string]int{}
		var decisions []routingDecision
		defer func() {
			for _, decision := range decisions {
				decision.done()
			}
		}()
		for range 6 {
			response := httptest.NewRecorder()
			ordered, decision := s.route(response, []*BackendRef{terminating, liveA, liveB}, "tenant", "m", 0, nil)
			Expect(ordered[0].Terminating).To(BeFalse())
			Expect(decision.backend.Terminating).To(BeFalse())
			chosen[decision.backend.Name]++
			decisions = append(decisions, decision)
		}
		Expect(chosen).To(Equal(map[string]int{"live-a": 3, "live-b": 3}))
	})

	// Mutation that must turn this red: omit the terminating fallback from the ordered result.
	It("keeps the terminating backend at the tail", func() {
		liveA := routeRef("live-a", platformv1.RoutingPolicyLeastQueue)
		liveB := routeRef("live-b", platformv1.RoutingPolicyLeastQueue)
		terminating := routeRef("terminating", platformv1.RoutingPolicyLeastQueue)
		terminating.Terminating = true
		s := &Server{}
		ordered, decision := s.route(httptest.NewRecorder(), []*BackendRef{terminating, liveA, liveB}, "tenant", "m", 0, nil)
		defer decision.done()
		Expect(routedNames(ordered)).To(ConsistOf("live-a", "live-b", "terminating"))
		Expect(ordered[len(ordered)-1]).To(BeIdenticalTo(terminating))
	})

	// Mutation that must turn this red: compute the shared-store guard's routing policy from all backends.
	It("refuses live PrefixAffinity backends under the shared store when a terminating backend has no policy", func() {
		liveA := routeRef("live-a", platformv1.RoutingPolicyPrefixAffinity)
		liveB := routeRef("live-b", platformv1.RoutingPolicyPrefixAffinity)
		terminating := routeRef("terminating", "")
		terminating.Terminating = true
		s := newAdmissionServer("", tierPremium, AdmissionOff, offAdmitter{})
		s.useSharedLimiter(stubLimiter{allow: true})
		s.refsOverride = func(string) []*BackendRef {
			return []*BackendRef{liveA, terminating, liveB}
		}

		body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hello"}]}`
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(body))

		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable))
		expectJSONError(rr, "single_gateway_required")
		Expect(s.router).To(BeNil())
	})
})
