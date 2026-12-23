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
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// One bucket per tenant is what keeps a tenant's burst from spending another tenant's allowance.
// Mutation that turns both specs red: key every request of bucketRegistry.Reserve to one bucket.
var _ = Describe("the rate limit of one tenant beside another's", func() {
	It("leaves a second tenant's bucket full when the first has spent its own", func() {
		b := newBucketRegistry()
		one := &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 1, Burst: 1}
		Expect(b.Allow("a", one)).To(BeTrue())
		Expect(b.Allow("a", one)).To(BeFalse())
		Expect(b.Allow("b", one)).To(BeTrue(), "tenant b was refused for what tenant a spent")
		Expect(b.Allow("b", one)).To(BeFalse(), "tenant b got more than its own burst")
		Expect(b.Allow("a", one)).To(BeFalse(), "tenant a got a token back when tenant b was served")
	})

	It("answers the first tenant 429 and the second 200 through the handler", func() {
		const otherKey, otherTenant = "k2", "team-audio"
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
		DeferCleanup(up.Close)
		policy := func(name, tenant string, burst int32) *platformv1.GPUQuotaPolicy {
			return &platformv1.GPUQuotaPolicy{Name: name, Spec: platformv1.GPUQuotaPolicySpec{Tenant: tenant, TargetNamespace: testTenantNS,
				RateLimit: &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 1, Burst: burst}}}
		}
		s := &Server{
			Client: newRouterClient(
				&corev1.Secret{Name: testSecret, Namespace: testGatewayNS,
					Data: map[string][]byte{testKey: []byte(testTenant), otherKey: []byte(otherTenant)}},
				// The two policies differ, so a shared bucket cannot pass by being rebuilt alike for both.
				policy("p1", testTenant, 1), policy("p2", otherTenant, 2),
				newInfD("llama", testTenantNS, testModel, 8080, time.Now())),
			Namespace: testGatewayNS, APIKeySecret: testSecret, buckets: newBucketRegistry(),
		}
		s.markReady()
		u, err := url.Parse(up.URL)
		Expect(err).NotTo(HaveOccurred())
		s.backendOverride = func(string) *url.URL { return u }
		send := func(key string) int {
			r := authedRequest(`{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}]}`)
			r.Header.Set("Authorization", "Bearer "+key)
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, r)
			return rr.Code
		}
		Expect(send(testKey)).To(Equal(http.StatusOK))
		Expect(send(testKey)).To(Equal(http.StatusTooManyRequests))
		Expect(send(otherKey)).To(Equal(http.StatusOK), "the second tenant was refused for what the first spent")
		Expect(send(otherKey)).To(Equal(http.StatusOK))
		Expect(send(otherKey)).To(Equal(http.StatusTooManyRequests), "the second tenant got more than its own burst of 2")
		// A bucket shared and rebuilt for each tenant's settings would be full again here.
		Expect(send(testKey)).To(Equal(http.StatusTooManyRequests), "the first tenant got a token back when the second was served")
	})
})

// An operator's edit of a policy must reach a tenant that has already sent a request, whose bucket exists.
// Mutation that turns the first two specs red: never apply changed values to an existing bucket.
var _ = Describe("a rate limit changed after the tenant's first request", func() {
	// An edit must not be a way to a fresh burst.
	// Mutation that turns this red: replace the bucket with a new, full one when the values change.
	It("keeps what the tenant has already spent", func() {
		b := newBucketRegistry()
		Expect(b.Allow("t", &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 1, Burst: 1})).To(BeTrue())
		// A refill of one token a minute adds nothing within the spec, so the raised burst is still empty.
		Expect(b.Allow("t", &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 1, Burst: 2})).To(BeFalse(),
			"the edit handed the tenant a full bucket")
	})

	It("applies a lowered burst to the bucket that exists", func() {
		b := newBucketRegistry()
		// A refill of one token a minute adds nothing within the spec.
		Expect(b.Allow("t", &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 1, Burst: 3})).To(BeTrue())
		lowered := &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 1, Burst: 1}
		Expect(b.Allow("t", lowered)).To(BeTrue())
		Expect(b.Allow("t", lowered)).To(BeFalse(), "the bucket still holds the third token of the old burst")
	})

	It("applies a raised rate to the bucket that exists", func() {
		b := newBucketRegistry()
		slow := &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 1, Burst: 1}
		Expect(b.Allow("t", slow)).To(BeTrue())
		Expect(b.Allow("t", slow)).To(BeFalse())
		// At the old rate the next token is a minute away, and at the new one a millisecond.
		raised := &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 60000, Burst: 1}
		Eventually(func() bool { return b.Allow("t", raised) }, "2s", "5ms").Should(BeTrue(), "the tenant is still throttled at the old rate")
	})
})
