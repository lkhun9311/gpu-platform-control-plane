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

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The condition type and reason as the controller writes them on the wire.
// They are spelled out rather than imported so a rename on either side turns these specs red.
const (
	wireAvailable       = "Available"
	wireServiceConflict = "ServiceConflict"
)

// withAvailable stamps the Available condition the controller writes, at the object's current generation.
func withAvailable(d *platformv1.InferenceDeployment, status metav1.ConditionStatus, reason string) *platformv1.InferenceDeployment {
	if d.Generation == 0 {
		d.Generation = 1
	}
	meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
		Type: wireAvailable, Status: status, Reason: reason, ObservedGeneration: d.Generation,
	})
	return d
}

// routedNames is the backend names a request may reach, head first.
func routedNames(refs []*BackendRef) []string {
	names := make([]string, 0, len(refs))
	for _, r := range refs {
		names = append(names, r.Name)
	}
	return names
}

// The Service of a ServiceConflict deployment is somebody else's object, so a request sent to it leaves the platform.
// Each case below names the names a request may reach, and a conflicting name in that list is a request sent to it.
// Mutation that must turn these red: drop the ServiceConflict filter in backendsFor.
var _ = Describe("backendsFor with a ServiceConflict", func() {
	ctx := context.Background()
	now := time.Now()
	conflicting := func(name string, created time.Time) *platformv1.InferenceDeployment {
		return withAvailable(newInfD(name, "vision", "m", 8080, created), metav1.ConditionFalse, wireServiceConflict)
	}

	It("returns ErrNoRoute when the only candidate conflicts", func() {
		s := &Server{Client: newRouterClient(conflicting("only", now))}
		_, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).To(MatchError(ErrNoRoute))
	})

	It("returns ErrNoRoute when every candidate conflicts", func() {
		s := &Server{Client: newRouterClient(conflicting("a", now.Add(-time.Hour)), conflicting("b", now))}
		_, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).To(MatchError(ErrNoRoute))
	})

	It("drops the oldest candidate when it conflicts and routes to the next", func() {
		s := &Server{Client: newRouterClient(conflicting("old", now.Add(-time.Hour)), newInfD("new", "vision", "m", 8080, now))}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"new"}))
	})

	It("drops a conflicting fallback candidate from the tail", func() {
		s := &Server{Client: newRouterClient(newInfD("old", "vision", "m", 8080, now.Add(-time.Hour)), conflicting("new", now))}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"old"}))
	})

	// A spec edit bumps the generation before the controller has looked again, and the foreign Service is still there.
	// Mutation that must turn this red: require the condition's observedGeneration to equal the generation.
	It("keeps the conflict after a generation bump the controller has not observed", func() {
		d := conflicting("bumped", now)
		d.Generation = 2
		s := &Server{Client: newRouterClient(d)}
		_, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).To(MatchError(ErrNoRoute))
	})

	// A rollout reports Available=False too, and its old Pods are still serving behind an owned Service.
	It("still routes to a backend whose rollout is in progress", func() {
		d := withAvailable(newInfD("rolling", "vision", "m", 8080, now), metav1.ConditionFalse, "RolloutInProgress")
		s := &Server{Client: newRouterClient(d)}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"rolling"}))
	})

	It("routes to the backend again once the controller reports the conflict resolved", func() {
		c := newRouterClient(conflicting("healed", now))
		s := &Server{Client: c}
		_, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).To(MatchError(ErrNoRoute))

		var d platformv1.InferenceDeployment
		Expect(c.Get(ctx, types.NamespacedName{Name: "healed", Namespace: "vision"}, &d)).To(Succeed())
		withAvailable(&d, metav1.ConditionTrue, "MinimumReplicasAvailable")
		Expect(c.Update(ctx, &d)).To(Succeed())

		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"healed"}))
	})

	// A routing record fronts an engine Service someone else made, and says so on the object.
	// Only that explicit opt-in keeps it routable; the key is spelled out so a rename turns this red.
	// Mutation that must turn this red: ignore the opt-in annotation in backendsFor.
	It("routes to a conflicting backend that opted in to an unowned Service", func() {
		d := conflicting("record", now)
		d.Annotations = map[string]string{"platform.lkhun9311.github.io/route-to-unowned-service": "true"}
		s := &Server{Client: newRouterClient(d)}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"record"}))
	})

	It("still drops a conflicting backend whose opt-in is anything but true", func() {
		d := conflicting("record", now)
		d.Annotations = map[string]string{"platform.lkhun9311.github.io/route-to-unowned-service": "yes"}
		s := &Server{Client: newRouterClient(d)}
		_, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).To(MatchError(ErrNoRoute))
	})

	// The real resolver runs here, so the request would be proxied to llama.<ns>.svc and fail as 502 if it were sent.
	It("answers 404 through the pipeline when the only backend conflicts", func() {
		s := newProxyServer("", 600)
		var d platformv1.InferenceDeployment
		Expect(s.Client.Get(ctx, types.NamespacedName{Name: "llama", Namespace: testTenantNS}, &d)).To(Succeed())
		withAvailable(&d, metav1.ConditionFalse, wireServiceConflict)
		Expect(s.Client.Update(ctx, &d)).To(Succeed())

		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","messages":[{"role":"user","content":"hi"}]}`))
		Expect(rr.Code).To(Equal(http.StatusNotFound))
	})
})
