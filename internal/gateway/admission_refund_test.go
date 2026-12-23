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
	"net/url"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

var _ = Describe("static-cap tokens of a request that is refused after admission", func() {
	ctx := context.Background()
	backend := &BackendRef{Namespace: "vision-ns", Name: "llama"}
	long := RequestMeta{EstInputTokens: 4096}
	// The bucket holds one long request and never refills, so whether a second fits says whether the tokens came back.
	fits := func(a *staticCapAdmitter) bool {
		ok, _ := a.Admit(ctx, long, backend, "t", tierStandard)
		return ok
	}

	It("gives the tokens back, and no more than were spent", func() {
		a := newStaticCapAdmitter(0, 4096, 4096)
		Expect(fits(a)).To(BeTrue())
		Expect(fits(a)).To(BeFalse(), "the bucket should be empty after one long request")
		refundAdmission(a, long, backend, reasonWithinBudget, time.Now())
		// A second refund of the same request must not leave room for two.
		refundAdmission(a, long, backend, reasonWithinBudget, time.Now())
		Expect(fits(a)).To(BeTrue(), "the refund did not return the tokens")
		Expect(fits(a)).To(BeFalse(), "the bucket held more than its burst after a refund")
	})

	// A bucket of two requests shows the size of the refund, which a bucket of one hides behind its burst.
	// Mutation that turns this red: give back twice the request's tokens.
	It("gives back exactly the request's tokens", func() {
		a := newStaticCapAdmitter(0, 8192, 4096)
		Expect(fits(a)).To(BeTrue())
		Expect(fits(a)).To(BeTrue())
		refundAdmission(a, long, backend, reasonWithinBudget, time.Now())
		Expect(fits(a)).To(BeTrue())
		Expect(fits(a)).To(BeFalse(), "one refund made room for two requests")
	})

	// A full bucket spent and refilled while the request waited has its tokens again, and another request may have used them.
	// Mutation that turns this red: give the whole charge back whatever time has passed.
	It("keeps back what the bucket regained while the request waited", func() {
		a := newStaticCapAdmitter(1024, 8192, 4096)
		now := time.Now()
		a.now = func() time.Time { return now }
		spentAt := now
		Expect(fits(a)).To(BeTrue())
		// The refill of 4s is the whole charge, so the bucket is full again and serves two requests.
		now = now.Add(4 * time.Second)
		Expect(fits(a)).To(BeTrue())
		Expect(fits(a)).To(BeTrue())
		refundAdmission(a, long, backend, reasonWithinBudget, spentAt)
		Expect(fits(a)).To(BeFalse(), "a late refund let more through than the burst")
	})

	// Mutation that turns this red: round what the bucket regained up.
	It("leaves room for a request as large as the burst after a refund made at once", func() {
		a := newStaticCapAdmitter(1000, 4096, 4096)
		now := time.Now()
		a.now = func() time.Time { return now }
		spentAt := now
		Expect(fits(a)).To(BeTrue())
		now = now.Add(100 * time.Microsecond)
		refundAdmission(a, long, backend, reasonWithinBudget, spentAt)
		Expect(fits(a)).To(BeTrue(), "the refund was short by a fraction of a token")
	})

	It("gives back the rest of a charge the bucket regained in part", func() {
		a := newStaticCapAdmitter(1024, 8192, 4096)
		now := time.Now()
		a.now = func() time.Time { return now }
		spentAt := now
		Expect(fits(a)).To(BeTrue())
		now = now.Add(time.Second)
		refundAdmission(a, long, backend, reasonWithinBudget, spentAt)
		Expect(a.limiterFor(backendKey(backend)).TokensAt(now)).To(BeNumerically("~", 8192, 0.01))
	})

	// Mutation that turns this red: refund whatever the admit reason was.
	It("gives nothing back for an admit that spent nothing", func() {
		a := newStaticCapAdmitter(0, 8192, 4096)
		Expect(fits(a)).To(BeTrue())
		Expect(fits(a)).To(BeTrue())
		for _, reason := range []string{reasonBelowThreshold, reasonPremiumTier, ""} {
			refundAdmission(a, long, backend, reason, time.Now())
		}
		Expect(fits(a)).To(BeFalse(), "an admit that left the bucket alone was refunded")
	})

	It("does nothing for an admitter that spends nothing", func() {
		Expect(func() { refundAdmission(offAdmitter{}, long, backend, reasonWithinBudget, time.Now()) }).NotTo(Panic())
	})

	// Two tenants share one backend and so one bucket.
	// The first is at its in-flight cap, and its next long request was admitted, spent the bucket and was then refused.
	// Mutation that turns this red: return from the refused reservation without calling refundAdmission.
	It("leaves the backend's bucket to another tenant when the in-flight cap refuses the request", func() {
		const otherKey, otherTenant = "k2", "team-audio"
		release := make(chan struct{})
		var once sync.Once
		open := func() { once.Do(func() { close(release) }) }
		held := make(chan struct{}, 1)
		// A short request is held open, so its tenant is at an in-flight cap of 1; every other request answers at once.
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Hold") != "" {
				held <- struct{}{}
				<-release
			}
			w.WriteHeader(http.StatusOK)
		}))
		DeferCleanup(up.Close)
		DeferCleanup(open)

		secret := &corev1.Secret{Name: testSecret, Namespace: testGatewayNS,
			Data: map[string][]byte{testKey: []byte(testTenant), otherKey: []byte(otherTenant)}}
		policy := func(name, tenant string) *platformv1.GPUQuotaPolicy {
			return &platformv1.GPUQuotaPolicy{
				Name: name, Annotations: map[string]string{tierAnnotation: tierStandard},
				Spec: platformv1.GPUQuotaPolicySpec{Tenant: tenant, TargetNamespace: testTenantNS,
					RateLimit: &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 6000, Burst: 100}},
			}
		}
		// The bucket holds exactly one eligible request of 4096 tokens and never refills.
		s := &Server{
			Client: newRouterClient(secret, policy("p1", testTenant), policy("p2", otherTenant),
				newInfD("llama", testTenantNS, testModel, 8080, time.Now())),
			Namespace: testGatewayNS, APIKeySecret: testSecret, buckets: newBucketRegistry(),
			mode: AdmissionStaticCap, admitter: newStaticCapAdmitter(0, 4096, 4096),
		}
		s.markReady()
		u, _ := url.Parse(up.URL)
		s.backendOverride = func(string) *url.URL { return u }
		_, err := s.InitInflightLimiter(InflightLimits{Default: 1, Tenants: map[string]int{}}, nil)
		Expect(err).NotTo(HaveOccurred())
		gw := httptest.NewServer(s.Handler())
		// The held request is let go before the gateway closes, which waits for it.
		var holder sync.WaitGroup
		DeferCleanup(func() {
			open()
			holder.Wait()
			gw.Close()
		})
		send := func(key, body string, hold bool) *http.Response {
			req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			if hold {
				req.Header.Set("X-Hold", "1")
			}
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			_ = resp.Body.Close()
			return resp
		}
		short := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}]}`

		holder.Go(func() {
			defer GinkgoRecover()
			send(testKey, short, true)
		})
		Eventually(held, "2s").Should(Receive())
		// The first tenant is at its cap, so this long request is refused without being served.
		refused := send(testKey, eligibleLongBody, false)
		Expect(refused.StatusCode).To(Equal(http.StatusTooManyRequests))
		Expect(refused.Header.Get(HeaderAdmissionReason)).To(Equal(reasonWithinBudget))
		// No eligible request has been served, so the other tenant's first one must fit the bucket.
		other := send(otherKey, eligibleLongBody, false)
		Expect(other.StatusCode).To(Equal(http.StatusOK), "the bucket was emptied by a request that was never served")
		// The bucket is spent by the request that was served, so the refund returned one request's tokens and no more.
		again := send(otherKey, eligibleLongBody, false)
		Expect(again.StatusCode).To(Equal(http.StatusTooManyRequests))
		Expect(again.Header.Get(HeaderAdmissionReason)).To(Equal(reasonInputRateLimit))
	})
})
