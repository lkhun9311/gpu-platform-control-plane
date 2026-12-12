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

	// A routing policy may choose the terminating backend, so the request-level order must demote it again.
	// Mutation that must turn this red: return the policy's terminating choice as the head.
	It("never makes a terminating backend the request head while a live backend exists", func() {
		live := routeRef("live", platformv1.RoutingPolicyRoundRobin)
		terminating := routeRef("terminating", platformv1.RoutingPolicyRoundRobin)
		terminating.Terminating = true
		s := &Server{}
		response := httptest.NewRecorder()
		ordered, decision := s.route(response, []*BackendRef{terminating, live}, "tenant", "m", 0, nil)
		defer decision.done()
		Expect(routedNames(ordered)).To(Equal([]string{"live", "terminating"}))
		Expect(decision.backend.Name).To(Equal("live"))
		Expect(response.Header().Get(HeaderRoutingBackend)).To(Equal("ns/live"))
	})
})
