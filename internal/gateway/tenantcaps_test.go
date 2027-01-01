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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// setTenantCaps edits the tenant's policy as an operator would, while the gateway serves.
func setTenantCaps(s *Server, output, open int32) {
	var p platformv1.GPUQuotaPolicy
	Expect(s.Client.Get(context.Background(), client.ObjectKey{Name: "vision-policy"}, &p)).To(Succeed())
	p.Spec.MaxOutputTokens, p.Spec.MaxOpenRequests = output, open
	Expect(s.Client.Update(context.Background(), &p)).To(Succeed())
}

// postChat sends one completion, bounded so that a mutation that leaves it open fails the spec instead of hanging the suite.
func postChat(ctx context.Context, url, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+testKey)
	return (&http.Client{Timeout: 30 * time.Second}).Do(req)
}

var _ = Describe("the policy's output cap", func() {
	// engineLimit is what vLLM v0.27.1 takes as the limit of one completion: max_completion_tokens unless it is null, and else max_tokens.
	// -1 stands for none, where vLLM runs to the end of the context.
	engineLimit := func(body string) int {
		var b struct {
			A *int `json:"max_completion_tokens"`
			B *int `json:"max_tokens"`
		}
		ExpectWithOffset(1, json.Unmarshal([]byte(body), &b)).To(Succeed())
		switch {
		case b.A != nil:
			return *b.A
		case b.B != nil:
			return *b.B
		}
		return -1
	}
	// send returns the answer and every body the engine got.
	send := func(output int32, fields string) (int, string, []string) {
		var mu sync.Mutex
		var got []string
		up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			defer mu.Unlock()
			got = append(got, string(b))
		}))
		DeferCleanup(up.Close)
		s := newAdmissionServer(up.URL, tierStandard, AdmissionOff, nil)
		if output > 0 {
			setTenantCaps(s, output, 0)
		}
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(gw.Close)
		r, err := postChat(context.Background(), gw.URL, `{"model":"`+testModel+`","messages":[{"role":"user","content":"hi"}]`+fields+`}`)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = r.Body.Close() }()
		b, err := io.ReadAll(r.Body)
		Expect(err).NotTo(HaveOccurred())
		mu.Lock()
		defer mu.Unlock()
		return r.StatusCode, string(b), got
	}

	// Mutations that turn this red: skip capOutput, drop a name from outputLimitFields, or read only the first name found.
	DescribeTable("refuses with a 400 that names the cap, and no engine sees it", func(fields string) {
		code, answer, engine := send(100, fields)
		Expect(code).To(Equal(http.StatusBadRequest))
		Expect(answer).To(ContainSubstring(`"output_limit"`))
		Expect(answer).To(ContainSubstring("100"))
		Expect(engine).To(BeEmpty())
	},
		Entry("max_tokens over", `,"max_tokens":101`),
		Entry("max_completion_tokens over", `,"max_completion_tokens":101`),
		Entry("the older name over, beside a small newer one", `,"max_completion_tokens":5,"max_tokens":101`),
		Entry("the newer name over, beside a small older one", `,"max_tokens":5,"max_completion_tokens":101`),
		Entry("a name spelled with an escape", `,"max\u005ftokens":101`),
		Entry("a duplicate whose last value is over", `,"max_tokens":5,"max_tokens":101`),
		Entry("more than any integer type holds", `,"max_tokens":99999999999999999999999`),
		// The engine coerces these to an integer, so they are limits and not errors to it.
		Entry("a string", `,"max_tokens":"5"`),
		Entry("a whole float", `,"max_tokens":5.0`),
		Entry("an exponent", `,"max_tokens":1e9`),
		Entry("a boolean", `,"max_tokens":true`),
		Entry("zero", `,"max_tokens":0`),
		Entry("negative", `,"max_tokens":-1`),
		Entry("a list", `,"max_tokens":[5]`),
		// n multiplies the output.
		Entry("two completions that together are over", `,"n":2,"max_tokens":51`),
		Entry("more completions than the cap has tokens", `,"n":101`),
		Entry("an n the engine coerces", `,"n":"2","max_tokens":51`),
	)

	// Mutations that turn this red: compare with >= in boundOutput, leave max_tokens out of a request without a limit, or write the cap undivided.
	DescribeTable("serves a request within the cap, and the engine is given a limit within it", func(fields string, want int) {
		code, answer, engine := send(100, fields)
		Expect(code).To(Equal(http.StatusOK), answer)
		Expect(engine).To(HaveLen(1))
		Expect(engineLimit(engine[0])).To(Equal(want))
		// One copy only, because an engine whose parser keeps the first of two would read another value than the gateway.
		Expect(strings.Count(engine[0], `"max_tokens"`)).To(Equal(1))
	},
		Entry("at the cap", `,"max_tokens":100`, 100),
		Entry("at the cap in the newer name", `,"max_completion_tokens":100`, 100),
		Entry("both names within it", `,"max_tokens":100,"max_completion_tokens":7`, 7),
		Entry("no limit", ``, 100),
		Entry("null, which the engine reads as no limit", `,"max_tokens":null,"max_completion_tokens":null`, 100),
		Entry("null in the newer name only", `,"max_tokens":9,"max_completion_tokens":null`, 9),
		Entry("a name in another case, which the engine ignores", `,"Max_Tokens":5`, 100),
		Entry("a duplicate whose first value is over", `,"max_tokens":101,"max_tokens":5`, 5),
		Entry("two completions at half the cap", `,"n":2,"max_tokens":50`, 50),
		Entry("three completions and no limit", `,"n":3`, 33),
	)

	// An engine that knows only the older name would otherwise run a request that used the newer one without a limit.
	It("repeats the newer name's limit in the older one", func() {
		_, _, engine := send(100, `,"max_completion_tokens":7`)
		Expect(engine).To(HaveLen(1))
		Expect(engine[0]).To(ContainSubstring(`"max_tokens":7`))
	})

	// Mutation that turns this red: rewrite the body when the policy sets no cap.
	It("passes the body on as it came when the policy sets no cap", func() {
		fields := `, "max_tokens": 5, "max_tokens": 999999, "n": "2"`
		code, _, engine := send(0, fields)
		Expect(code).To(Equal(http.StatusOK))
		Expect(engine).To(Equal([]string{`{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}]` + fields + `}`}))
	})
})

// countingEngine answers a stream that stays open until it is let go, and counts the requests it holds.
//
// The count goes down before the handler returns, and net/http ends the response only after that.
// So a gateway that frees a slot at the end of an answer cannot have a new request counted beside the old one.
type countingEngine struct {
	url        string
	open, peak atomic.Int32
	served     atomic.Int32
	finish     chan struct{}
}

func newCountingEngine(hold time.Duration) *countingEngine {
	e := &countingEngine{finish: make(chan struct{})}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := e.open.Add(1)
		defer e.open.Add(-1)
		for p := e.peak.Load(); n > p && !e.peak.CompareAndSwap(p, n); p = e.peak.Load() {
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		var timeUp <-chan time.Time
		if hold > 0 {
			timeUp = time.After(hold)
		}
		select {
		case <-e.finish:
		case <-timeUp:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		e.served.Add(1)
	}))
	DeferCleanup(up.Close)
	e.url = up.URL
	return e
}

var _ = Describe("the policy's cap on open requests", func() {
	// Mutation that turns this red: prefer either cap over the other, or read 0 as a cap.
	DescribeTable("holds the smaller of the flag's cap and the policy's", func(flag, policy, want int) {
		s := &Server{inflightLimits: InflightLimits{Default: flag}}
		p := &platformv1.GPUQuotaPolicy{Spec: platformv1.GPUQuotaPolicySpec{MaxOpenRequests: int32(policy)}}
		Expect(s.openCap(testTenant, p)).To(Equal(want))
	},
		Entry("neither", 0, 0, 0),
		Entry("the flag alone", 5, 0, 5),
		Entry("the policy alone", 0, 5, 5),
		Entry("the policy is smaller", 5, 3, 3),
		Entry("the flag is smaller", 3, 5, 3),
	)

	// A gateway that could not build its store still starts when no flag asked for one, so this is what holds the cap then.
	// Mutation that turns this red: serve when no store is installed.
	It("refuses a capped tenant with 503 when the gateway has no store to count on, and serves it uncapped", func() {
		e := newCountingEngine(time.Millisecond)
		s := newAdmissionServer(e.url, tierStandard, AdmissionOff, nil)
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(gw.Close)
		body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
		ask := func() (int, string) {
			r, err := postChat(context.Background(), gw.URL, body)
			Expect(err).NotTo(HaveOccurred())
			b, _ := io.ReadAll(r.Body)
			return r.StatusCode, string(b)
		}
		code, _ := ask()
		Expect(code).To(Equal(http.StatusOK))
		setTenantCaps(s, 0, 5)
		code, answer := ask()
		Expect(code).To(Equal(http.StatusServiceUnavailable))
		Expect(answer).To(ContainSubstring(`"inflight_unavailable"`))
		Expect(e.served.Load()).To(Equal(int32(1)))
	})
})

var _ = Describe("the policy's cap on open requests in one process", func() {
	// Mutation that turns this red: install the memory store only when the flag caps a tenant.
	It("holds on the memory store of a gateway whose flag caps nobody, from the next request on", func() {
		e := newCountingEngine(0)
		s := newAdmissionServer(e.url, tierStandard, AdmissionOff, nil)
		_, err := s.InitInflightLimiter(InflightLimits{}, nil)
		Expect(err).NotTo(HaveOccurred())
		setTenantCaps(s, 0, 1)
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(gw.Close)
		ctx, leave := context.WithCancel(context.Background())
		DeferCleanup(leave)
		body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
		ask := func() int {
			r, err := postChat(ctx, gw.URL, body)
			Expect(err).NotTo(HaveOccurred())
			return r.StatusCode
		}
		Expect(ask()).To(Equal(http.StatusOK))
		Expect(ask()).To(Equal(http.StatusTooManyRequests))
		setTenantCaps(s, 0, 2)
		Expect(ask()).To(Equal(http.StatusOK))
		Expect(e.peak.Load()).To(Equal(int32(2)))
	})
})

var _ = Describe("the policy's cap on open requests over three gateways and one Redis", Ordered, func() {
	const ttl = 3 * time.Second
	ctx := context.Background()
	body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
	var redisAddr string
	var admin *redis.Client

	BeforeAll(func() {
		c, err := startRedis(ctx,
			testcontainers.WithCmd("redis-server", "--save", "", "--appendonly", "no"),
			testcontainers.WithExposedPorts("6379/tcp"),
			testcontainers.WithWaitStrategy(wait.ForListeningPort("6379/tcp").WithStartupTimeout(60*time.Second)))
		Expect(err).NotTo(HaveOccurred(), "these specs need Docker to start Redis; they fail rather than skip without it")
		DeferCleanup(func() { Expect(testcontainers.TerminateContainer(c)).To(Succeed()) })
		redisAddr, err = c.PortEndpoint(ctx, "6379/tcp", "")
		Expect(err).NotTo(HaveOccurred())
		admin = redis.NewClient(&redis.Options{Addr: redisAddr})
		DeferCleanup(admin.Close)
	})

	// replica is a gateway with no cap in its flags, so the policy's is the only one.
	replica := func(engine, addr, prefix string, open int32) (*Server, string) {
		s := newAdmissionServer(engine, tierStandard, AdmissionOff, nil)
		closeStore, err := s.InitInflightLimiter(InflightLimits{}, &RedisInflightConfig{
			Addr: addr, KeyPrefix: prefix, Timeout: 500 * time.Millisecond, LeaseTTL: ttl})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(closeStore)
		setTenantCaps(s, 0, open)
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(gw.Close)
		return s, gw.URL
	}
	replicas := func(engine string, open int32) (servers []*Server, urls []string, prefix string) {
		prefix = uniquePrefix()
		// A fresh prefix starts with the hold a Redis without data starts with, and only the restart spec is about it.
		Expect(admin.Set(ctx, prefix+"hold", "0", 0).Err()).To(Succeed())
		for range 3 {
			s, u := replica(engine, redisAddr, prefix, open)
			servers, urls = append(servers, s), append(urls, u)
		}
		return servers, urls, prefix
	}
	// open starts a stream and returns once the engine has it.
	open := func(ctx context.Context, url string) *http.Response {
		r, err := postChat(ctx, url, body)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		ExpectWithOffset(1, r.StatusCode).To(Equal(http.StatusOK))
		// Runs before the servers close, which would otherwise wait for a stream the spec left open.
		DeferCleanup(r.Body.Close)
		return r
	}
	ask := func(url string) int {
		r, err := postChat(ctx, url, body)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		defer func() { _ = r.Body.Close() }()
		return r.StatusCode
	}

	// Mutations that turn this red: leave the policy out of openCap, or count in each process.
	It("never has more than the cap at the engine, and reaches it", func() {
		e := newCountingEngine(30 * time.Millisecond)
		_, urls, _ := replicas(e.url, 4)
		var wg sync.WaitGroup
		var full, other atomic.Int32
		for i := range 24 {
			wg.Go(func() {
				for range 10 {
					r, err := postChat(ctx, urls[i%3], body)
					if err != nil {
						other.Add(1)
						continue
					}
					_, _ = io.Copy(io.Discard, r.Body)
					_ = r.Body.Close()
					switch r.StatusCode {
					case http.StatusOK:
					case http.StatusTooManyRequests:
						full.Add(1)
					default:
						other.Add(1)
					}
				}
			})
		}
		wg.Wait()
		Expect(other.Load()).To(BeZero())
		Expect(full.Load()).NotTo(BeZero(), "nothing was refused, so the cap was never tested")
		Expect(e.peak.Load()).To(Equal(int32(4)))
	})

	// Mutation that turns this red: do not release the lease when the client leaves.
	It("gives the slot of a cancelled request back to another replica", func() {
		e := newCountingEngine(0)
		_, urls, _ := replicas(e.url, 1)
		leaving, leave := context.WithCancel(ctx)
		DeferCleanup(leave)
		_ = open(leaving, urls[0])
		Expect(ask(urls[1])).To(Equal(http.StatusTooManyRequests))
		leave()
		// Well inside one lease, so it is the release that gave it back and not the expiry.
		Eventually(func() int { return ask(urls[1]) }, ttl/2, 20*time.Millisecond).Should(Equal(http.StatusOK))
	})

	// The killed replica is one Redis stops hearing from: it renews nothing and releases nothing.
	// Mutation that turns this red: give the reservation no expiry.
	It("gives the slots of a killed replica back within one lease", func() {
		e := newCountingEngine(0)
		_, urls, prefix := replicas(e.url, 2)
		p := newSwitchProxy(redisAddr)
		_, doomed := replica(e.url, p.addr(), prefix, 2)
		_, _ = open(ctx, doomed), open(ctx, doomed)
		p.cut.Store(true)
		p.dropAll()
		killed := time.Now()
		Expect(ask(urls[0])).To(Equal(http.StatusTooManyRequests), "a dead replica's slots are held until its leases end")
		Eventually(func() int { return ask(urls[0]) }, 2*ttl, 50*time.Millisecond).Should(Equal(http.StatusOK))
		Expect(time.Since(killed)).To(BeNumerically("<", ttl+time.Second))
		Expect(e.peak.Load()).To(Equal(int32(2)), "the slots were given away while their requests still ran")
	})

	// Mutations that turn this red: admit during the hold, or do not re-assert the live leases in it.
	It("refuses while a store that lost its data recovers, and then still counts what is open", func() {
		e := newCountingEngine(0)
		_, urls, prefix := replicas(e.url, 2)
		first, second := open(ctx, urls[0]), open(ctx, urls[1])
		Expect(admin.Del(ctx, prefix+"hold", prefix+"ttl", prefix+"t:"+testTenant).Err()).To(Succeed())
		Expect(ask(urls[2])).To(Equal(http.StatusServiceUnavailable))
		Eventually(func() int { return ask(urls[2]) }, 2*ttl, 50*time.Millisecond).Should(Equal(http.StatusTooManyRequests))
		Consistently(func() int { return ask(urls[2]) }, time.Second, 50*time.Millisecond).Should(Equal(http.StatusTooManyRequests))
		Expect(e.peak.Load()).To(Equal(int32(2)))
		close(e.finish)
		for _, r := range []*http.Response{first, second} {
			_, err := io.ReadAll(r.Body)
			Expect(err).NotTo(HaveOccurred(), "the restart ended a request that was being served")
		}
	})

	// Mutation that turns this red: compare the count with the cap a request was admitted under, or end requests over the new one.
	It("ends nothing when the cap is lowered, and admits nothing until fewer than it are open", func() {
		e := newCountingEngine(0)
		servers, urls, _ := replicas(e.url, 3)
		var held []*http.Response
		for _, u := range urls {
			held = append(held, open(ctx, u))
		}
		for _, s := range servers {
			setTenantCaps(s, 0, 1)
		}
		for left := int32(3); left > 0; left-- {
			Expect(ask(urls[0])).To(Equal(http.StatusTooManyRequests), "%d open under a cap of 1", left)
			Expect(e.open.Load()).To(Equal(left), "lowering the cap ended a request")
			e.finish <- struct{}{}
			Eventually(e.open.Load).Should(Equal(left - 1))
		}
		for _, r := range held {
			b, err := io.ReadAll(r.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(b)).To(ContainSubstring("[DONE]"))
		}
		Eventually(func() int { return ask(urls[0]) }).Should(Equal(http.StatusOK))
		Expect(e.peak.Load()).To(Equal(int32(3)))
	})
})
