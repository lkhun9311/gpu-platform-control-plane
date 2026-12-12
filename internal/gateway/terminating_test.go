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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// A foreground delete, which is how Argo CD prunes, removes the deployment's Service before the deployment itself.
// A request routed to it in that window fails its lookup and falls back, which the Argo CD rehearsal's guard saw as four
// requests answered by a backend other than the one routed to.
// Mutation that must turn these red: drop the terminating filter in backendsFor.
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

	It("drops a terminating canary while the stable serves", func() {
		s := &Server{Client: newRouterClient(newInfD("stable", "vision", "m", 8080, now.Add(-time.Hour)),
			terminating("canary", now))}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"stable"}))
	})

	It("drops a terminating head and routes to the next", func() {
		s := &Server{Client: newRouterClient(terminating("old", now.Add(-time.Hour)),
			newInfD("new", "vision", "m", 8080, now))}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"new"}))
	})

	// The last deployment of a model still has draining Pods, so its going is no reason to refuse what they can answer.
	// Mutation that must turn this red: drop terminating deployments even when nothing else serves the model.
	It("keeps routing to a terminating deployment when it is the only one", func() {
		s := &Server{Client: newRouterClient(terminating("only", now))}
		refs, err := s.backendsFor(ctx, policyFor("vision"), "m")
		Expect(err).NotTo(HaveOccurred())
		Expect(routedNames(refs)).To(Equal([]string{"only"}))
	})
})
