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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

const (
	// tokenPrompt is what tokenEngine counts for every prompt.
	tokenPrompt = 10
	// otherKey and otherTenant are a second tenant beside the fixture's.
	otherKey    = "sk-other"
	otherTenant = "other"
)

// tokenEngine answers with as many tokens as max_tokens asks for, and says how many it served.
//
// The word in the prompt chooses how it ends: "hold" waits for finish, "die" breaks the stream off without a count, "error" is a 500, and "count" keeps a running count until its client leaves.
type tokenEngine struct {
	url    string
	served atomic.Int64
	open   atomic.Int32
	finish chan struct{}
	pace   time.Duration
	// mu guards bodies, what the engine was sent.
	mu     sync.Mutex
	bodies []string
}

func newTokenEngine(pace time.Duration) *tokenEngine {
	e := &tokenEngine{finish: make(chan struct{}), pace: pace}
	up := httptest.NewServer(http.HandlerFunc(e.answer))
	DeferCleanup(up.Close)
	e.url = up.URL
	return e
}

func (e *tokenEngine) answer(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	e.bodies = append(e.bodies, string(raw))
	e.mu.Unlock()
	var req struct {
		MaxTokens int  `json:"max_tokens"`
		Stream    bool `json:"stream"`
	}
	_ = json.Unmarshal(raw, &req)
	e.open.Add(1)
	defer e.open.Add(-1)
	body := string(raw)
	counts := fmt.Sprintf(`"usage":{"prompt_tokens":%d,"completion_tokens":%d}`, tokenPrompt, req.MaxTokens)
	flush := func() { _ = http.NewResponseController(w).Flush() }
	switch {
	case strings.Contains(body, `"error"`):
		w.WriteHeader(http.StatusInternalServerError)
		return
	case !req.Stream:
		time.Sleep(e.pace)
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":"x"}}],%s}`, counts)
		e.served.Add(int64(tokenPrompt + req.MaxTokens))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	if strings.Contains(body, `"count"`) {
		for n := 1; ; n++ {
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\n", tokenPrompt, n)
			flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")
	flush()
	if strings.Contains(body, `"die"`) {
		panic(http.ErrAbortHandler)
	}
	if strings.Contains(body, `"hold"`) {
		select {
		case <-e.finish:
		case <-r.Context().Done():
			return
		}
	}
	time.Sleep(e.pace)
	_, _ = fmt.Fprintf(w, "data: {\"choices\":[],%s}\n\ndata: [DONE]\n\n", counts)
	e.served.Add(int64(tokenPrompt + req.MaxTokens))
}

// tokenBody asks for out tokens; how is the word tokenEngine reads.
//
// A spec that asks again after an answer uses a stream, whose end the gateway sends only after the charge.
// An answer with a length is whole for its client a moment before that.
func tokenBody(how string, out int, stream bool) string {
	return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"max_tokens":%d,"stream":%t}`, testModel, how, out, stream)
}

// setTokenPolicy edits a policy as an operator would, while the gateway serves, and leaves the tenant without a request rate.
func setTokenPolicy(s *Server, name string, perMinute, output, open int32) {
	var p platformv1.GPUQuotaPolicy
	ExpectWithOffset(1, s.Client.Get(context.Background(), client.ObjectKey{Name: name}, &p)).To(Succeed())
	p.Spec.RateLimit = nil
	p.Spec.TokensPerMinute, p.Spec.MaxOutputTokens, p.Spec.MaxOpenRequests = perMinute, output, open
	p.Generation++ // The API server's part, which the fake client leaves out.
	ExpectWithOffset(1, s.Client.Update(context.Background(), &p)).To(Succeed())
}

// addOtherTenant gives the gateway a second tenant with a policy of its own.
func addOtherTenant(s *Server) {
	var keys corev1.Secret
	Expect(s.Client.Get(context.Background(), client.ObjectKey{Namespace: testGatewayNS, Name: testSecret}, &keys)).To(Succeed())
	keys.Data[otherKey] = []byte(otherTenant)
	Expect(s.Client.Update(context.Background(), &keys)).To(Succeed())
	Expect(s.Client.Create(context.Background(), &platformv1.GPUQuotaPolicy{Name: "other-policy",
		Spec: platformv1.GPUQuotaPolicySpec{Tenant: otherTenant, TargetNamespace: testTenantNS}})).To(Succeed())
}

// tokenAnswer is what a client got.
type tokenAnswer struct {
	code  int
	retry string
	body  string
}

// limited says that the token limit refused it.
func (a tokenAnswer) limited() bool {
	return a.code == http.StatusTooManyRequests && strings.Contains(a.body, `"token_limited"`)
}

func askTokens(ctx context.Context, gw, key, body string) (tokenAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gw+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return tokenAnswer{}, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return tokenAnswer{}, err
	}
	defer func() { _ = r.Body.Close() }()
	b, err := io.ReadAll(r.Body)
	return tokenAnswer{code: r.StatusCode, retry: r.Header.Get("Retry-After"), body: string(b)}, err
}

// hookedTokens runs a spec's code where the gateway asks the budget and where it charges it.
type hookedTokens struct {
	TokenLimiter
	onBudget, onCharge func()
}

func (h hookedTokens) Budget(ctx context.Context, tenant string, rate TokenRate) (bool, time.Duration, error) {
	if h.onBudget != nil {
		h.onBudget()
	}
	return h.TokenLimiter.Budget(ctx, tenant, rate)
}

func (h hookedTokens) Charge(ctx context.Context, tenant string, rate TokenRate, tokens int64) error {
	if h.onCharge != nil {
		h.onCharge()
	}
	return h.TokenLimiter.Charge(ctx, tenant, rate, tokens)
}

// aMinute is a rate without an edit to its name, for a spec that does not order edits.
func aMinute(tokens int32) TokenRate {
	return TokenRate{PerMinute: tokens}
}

// ratedTokens notes the rate each question and each charge came with.
type ratedTokens struct {
	TokenLimiter
	asked, charged *[]int32
}

func (r ratedTokens) Budget(ctx context.Context, tenant string, rate TokenRate) (bool, time.Duration, error) {
	*r.asked = append(*r.asked, rate.PerMinute)
	return r.TokenLimiter.Budget(ctx, tenant, rate)
}

func (r ratedTokens) Charge(ctx context.Context, tenant string, rate TokenRate, tokens int64) error {
	*r.charged = append(*r.charged, rate.PerMinute)
	return r.TokenLimiter.Charge(ctx, tenant, rate, tokens)
}

// waitingAdmitter stands for an admission control that held the request while during ran.
type waitingAdmitter struct{ during func() }

func (a waitingAdmitter) Admit(context.Context, RequestMeta, *BackendRef, string, string) (bool, string) {
	a.during()
	return true, ""
}

var _ = Describe("the policy's token rate in one process", func() {
	ctx := context.Background()
	serve := func(e *tokenEngine, perMinute, open int32) (*Server, string) {
		s := newAdmissionServer(e.url, tierStandard, AdmissionOff, nil)
		s.InitRateLimiter()
		_, err := s.InitInflightLimiter(InflightLimits{}, nil)
		Expect(err).NotTo(HaveOccurred())
		setTokenPolicy(s, "vision-policy", perMinute, 0, open)
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(gw.Close)
		return s, gw.URL
	}
	ask := func(url, body string) tokenAnswer {
		a, err := askTokens(ctx, url, testKey, body)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return a
	}

	// The limit needs the engine's count, which a gateway without a usage ledger did not ask for.
	// Mutations that turn this red: install no store with the memory limiter, or meter only when a ledger is kept.
	It("holds on the memory store of a gateway that keeps no usage ledger", func() {
		for _, stream := range []bool{true, false} {
			e := newTokenEngine(0)
			s, url := serve(e, 1, 0)
			a := ask(url, tokenBody("hi", 50, stream))
			Expect(a.code).To(Equal(http.StatusOK))
			if stream {
				Expect(e.bodies[0]).To(ContainSubstring(`"include_usage":true`))
				Expect(a.body).NotTo(ContainSubstring(`"usage"`), "the caller did not ask for the count")
			}
			Eventually(func() bool {
				ok, _, err := s.tokens.Budget(ctx, testTenant, aMinute(1))
				return err == nil && !ok
			}).Should(BeTrue())
			Expect(ask(url, tokenBody("hi", 50, stream)).limited()).To(BeTrue())
			Expect(e.bodies).To(HaveLen(1))
		}
	})

	// Mutation that turns this red: serve when no store is installed.
	It("refuses with 503 when the gateway has no store to count tokens on", func() {
		e := newTokenEngine(0)
		s, url := serve(e, 5, 0)
		s.tokens = nil
		a := ask(url, tokenBody("hi", 1, true))
		Expect(a.code).To(Equal(http.StatusServiceUnavailable))
		Expect(a.body).To(ContainSubstring(`"rate_limit_unavailable"`))
		Expect(e.bodies).To(BeEmpty())
	})

	// Mutation that turns this red: meter, rewrite or charge a request of a policy without the field.
	It("passes a request on as it came and asks no store when the policy sets no rate", func() {
		e := newTokenEngine(0)
		s, url := serve(e, 0, 0)
		s.tokens = hookedTokens{onBudget: func() { Fail("asked") }, onCharge: func() { Fail("charged") }}
		body := tokenBody("hi", 5, true)
		Expect(ask(url, body).body).To(ContainSubstring(`"completion_tokens":5`), "nothing may be taken out of the answer either")
		Expect(e.bodies).To(Equal([]string{body}))
	})

	// The overshoot is bounded only when whoever passed the check holds a slot until its tokens are charged.
	// Otherwise any number of requests could pass it, wait, and go to the engine one after another.
	// Mutations that turn this red: ask the budget before the slot is taken, or give the slot back before the charge.
	It("asks the budget and charges it while the request holds its slot", func() {
		e := newTokenEngine(0)
		s, url := serve(e, 1000, 1)
		var held []bool
		slotTaken := func() {
			l, outcome, _, err := s.inflight.Acquire(ctx, testTenant, 1)
			if err == nil && outcome == inflightAdmitted {
				l.Release()
			}
			held = append(held, outcome == inflightFull)
		}
		s.tokens = hookedTokens{TokenLimiter: s.tokens, onBudget: slotTaken, onCharge: slotTaken}
		Expect(ask(url, tokenBody("hi", 5, true)).code).To(Equal(http.StatusOK))
		Expect(held).To(Equal([]bool{true, true}))
	})

	// A store can lose its data while a request runs, and the charge then makes a new budget.
	// Mutation that turns this red: charge at the rate the request arrived under.
	It("starts a lost budget at the rate in force when a request from before the edit ends", func() {
		e := newTokenEngine(0)
		s, url := serve(e, 600, 0)
		m := newTokenBudgets()
		now := time.Now()
		m.now = func() time.Time { return now }
		s.tokens = hookedTokens{TokenLimiter: m,
			onBudget: func() { setTokenPolicy(s, "vision-policy", 60, 0, 0) },
			onCharge: func() { clear(m.budgets) },
		}
		Expect(ask(url, tokenBody("hi", 100, true)).code).To(Equal(http.StatusOK))
		s.tokens = m
		Expect(ask(url, tokenBody("hi", 100, true)).limited()).To(BeTrue(), "100 tokens are more than the minute of 60 that the edit left")
	})

	// A request can wait in admission for longer than an operator takes to edit the policy.
	// What it arrived under would then undo the edit for everyone, because a question puts its rate into force.
	// Mutations that turn this red: ask, meter or charge by the rate the request arrived under.
	DescribeTable("holds a request that waited in admission to the rate of the moment it is decided",
		func(arrived, edited int32, asked, charged []int32) {
			e := newTokenEngine(0)
			s, url := serve(e, arrived, 0)
			var gotAsked, gotCharged []int32
			s.tokens = ratedTokens{s.tokens, &gotAsked, &gotCharged}
			s.admitter = waitingAdmitter{func() { setTokenPolicy(s, "vision-policy", edited, 0, 0) }}
			Expect(ask(url, tokenBody("hi", 5, true)).code).To(Equal(http.StatusOK))
			Expect(gotAsked).To(Equal(asked))
			Expect(gotCharged).To(Equal(charged))
		},
		Entry("lowered", int32(6000), int32(60), []int32{60}, []int32{60}),
		Entry("added", int32(0), int32(60), []int32{60}, []int32{60}),
		Entry("removed", int32(60), int32(0), nil, nil),
	)

	// The request was let in on the budget, so what it used is owed although the field is gone when it ends.
	// Mutation that turns this red: charge nothing when the policy sets no rate any more.
	It("charges a request whose rate was removed after it was let in", func() {
		e := newTokenEngine(0)
		s, url := serve(e, 60, 0)
		var asked, charged []int32
		s.tokens = hookedTokens{TokenLimiter: ratedTokens{s.tokens, &asked, &charged},
			onBudget: func() { setTokenPolicy(s, "vision-policy", 0, 0, 0) }}
		Expect(ask(url, tokenBody("hi", 5, true)).code).To(Equal(http.StatusOK))
		Expect(charged).To(Equal([]int32{60}))
	})

	// Without a policy to read there is no newer rate, and an unreadable one must not lift the limit.
	// Mutation that turns this red: read no policy as no rate.
	It("keeps the rate the request arrived under when no policy can be read", func() {
		s, _ := serve(newTokenEngine(0), 60, 0)
		Expect(s.tokenRateNow(ctx, "nobody", aMinute(60))).To(Equal(aMinute(60)))
	})

	// Mutation that turns this red: keep the slot of a request the budget refused.
	It("gives the slot of a refused request back", func() {
		e := newTokenEngine(0)
		s, url := serve(e, 1, 1)
		Expect(ask(url, tokenBody("hi", 50, true)).code).To(Equal(http.StatusOK))
		for range 3 {
			Expect(ask(url, tokenBody("hi", 50, true)).limited()).To(BeTrue())
		}
		setTokenPolicy(s, "vision-policy", 0, 0, 1)
		Expect(ask(url, tokenBody("hi", 50, true)).code).To(Equal(http.StatusOK))
	})
})

var _ = Describe("the policy's token rate over three gateways and one Redis", Ordered, ContinueOnFailure, func() {
	ctx := context.Background()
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

	// fleet is three gateways, each with its own clients and usage ledger, that share one Redis prefix.
	type fleet struct {
		servers []*Server
		urls    []string
		stores  []*usage.Store
		prefix  string
	}
	// newFleet reaches the rate limit store at addr, so a spec can take that store alone away.
	newFleet := func(engine, addr string, policy RedisFailurePolicy, configure func(*Server)) *fleet {
		f := &fleet{prefix: uniquePrefix()}
		inflight := uniquePrefix()
		// A fresh prefix starts with the hold a Redis without data starts with, which these specs are not about.
		Expect(admin.Set(ctx, inflight+"hold", "0", 0).Err()).To(Succeed())
		for range 3 {
			s := newAdmissionServer(engine, tierStandard, AdmissionOff, nil)
			closeLimiter, err := s.InitSharedRateLimiter(RedisRateLimitConfig{Addr: addr, KeyPrefix: f.prefix, Timeout: 500 * time.Millisecond, FailurePolicy: policy})
			Expect(err).NotTo(HaveOccurred())
			closeInflight, err := s.InitInflightLimiter(InflightLimits{}, &RedisInflightConfig{
				Addr: redisAddr, KeyPrefix: inflight, Timeout: 500 * time.Millisecond, LeaseTTL: 10 * time.Second})
			Expect(err).NotTo(HaveOccurred())
			store, err := usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
			Expect(err).NotTo(HaveOccurred())
			rec := usage.NewRecorder(store, 256, nil, nil)
			s.RecordUsage(&UsageLedger{Store: store, Recorder: rec})
			if configure != nil {
				configure(s)
			}
			gw := httptest.NewServer(s.Handler())
			DeferCleanup(func() {
				gw.Close()
				rec.Close()
				_ = store.Close()
				_ = closeInflight()
				_ = closeLimiter()
			})
			f.servers, f.urls, f.stores = append(f.servers, s), append(f.urls, gw.URL), append(f.stores, store)
		}
		return f
	}
	setAll := func(f *fleet, perMinute, output, open int32) {
		for _, s := range f.servers {
			setTokenPolicy(s, "vision-policy", perMinute, output, open)
		}
	}
	// freeze gives a tenant a budget that does not refill for an hour, so what was charged can be read to the token.
	freeze := func(f *fleet, tenant string, tokens, perMinute int64) {
		now, err := admin.Time(ctx).Result()
		Expect(err).NotTo(HaveOccurred())
		Expect(admin.HSet(ctx, tokenKey(f.prefix, tenant), "tokens", tokens, "ts", now.Add(time.Hour).UnixMicro(), "tpm", perMinute).Err()).To(Succeed())
	}
	left := func(f *fleet, tenant string) float64 {
		n, err := admin.HGet(ctx, tokenKey(f.prefix, tenant), "tokens").Float64()
		Expect(err).NotTo(HaveOccurred())
		return n
	}
	// rows is the number of usage rows over every gateway's ledger and the tokens on them.
	rows := func(f *fleet) (n, tokens int64) {
		for _, st := range f.stores {
			got, err := st.Hourly(ctx, time.Unix(0, 0), time.Now().Add(time.Hour))
			Expect(err).NotTo(HaveOccurred())
			for _, r := range got {
				n, tokens = n+r.Requests, tokens+r.InputTokens+r.OutputTokens
			}
		}
		return n, tokens
	}
	ask := func(url, body string) tokenAnswer {
		a, err := askTokens(ctx, url, testKey, body)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return a
	}

	// Mutations that turn this red: count in each process, or charge nothing.
	It("keeps the tokens served in a window within the rate, the minute it starts with and the overshoot", func() {
		const perMinute, output, open = 6000, 50, 4
		e := newTokenEngine(20 * time.Millisecond)
		f := newFleet(e.url, redisAddr, RedisFailureClosed, nil)
		setAll(f, perMinute, output, open)
		var limited, other atomic.Int32
		var wg sync.WaitGroup
		began := time.Now()
		for i := range 12 {
			wg.Go(func() {
				for time.Since(began) < 4*time.Second {
					a, err := askTokens(ctx, f.urls[i%3], testKey, tokenBody("hi", output, i%2 == 0))
					switch {
					case err != nil:
						other.Add(1)
					case a.limited():
						limited.Add(1)
						time.Sleep(10 * time.Millisecond)
					case a.code != http.StatusOK && a.code != http.StatusTooManyRequests:
						other.Add(1)
					}
				}
			})
		}
		wg.Wait()
		window := time.Since(began)
		allowed := perMinute + perMinute*window.Minutes()
		served := float64(e.served.Load())
		AddReportEntry("tokens", fmt.Sprintf("served %.0f in %s; the rate and its minute allow %.0f; bound %.0f", served, window, allowed, allowed+open*(tokenPrompt+output)))
		Expect(other.Load()).To(BeZero())
		Expect(limited.Load()).NotTo(BeZero(), "nothing was refused, so the limit was never tested")
		Expect(served).To(BeNumerically(">", perMinute), "the refill was never used")
		Expect(served).To(BeNumerically("<=", allowed+open*(tokenPrompt+output)))
	})

	// The worst case, made on purpose: one token is left, and as many requests as may be open are let in on it.
	// Mutation that turns this red: charge before the answer, or stop a debt at zero.
	It("overshoots by every open request's tokens but the one that was left, and by no more", func() {
		const output, open = 50, 4
		e := newTokenEngine(0)
		f := newFleet(e.url, redisAddr, RedisFailureClosed, nil)
		setAll(f, 100_000, output, open)
		freeze(f, testTenant, 1, 100_000)
		var wg sync.WaitGroup
		for i := range open {
			wg.Go(func() {
				defer GinkgoRecover()
				Expect(ask(f.urls[i%3], tokenBody("hold", output, true)).code).To(Equal(http.StatusOK))
			})
		}
		Eventually(e.open.Load, 10*time.Second).Should(Equal(int32(open)))
		Expect(ask(f.urls[0], tokenBody("hi", output, true)).body).To(ContainSubstring(`"inflight_limited"`))
		close(e.finish)
		wg.Wait()
		Expect(left(f, testTenant)).To(BeNumerically("==", 1-open*(tokenPrompt+output)))
		for _, u := range f.urls {
			Expect(ask(u, tokenBody("hi", output, true)).limited()).To(BeTrue())
		}
	})

	// Mutations that turn this red: charge a guess when the engine gave no count, charge only complete answers, charge the output alone, or charge under the client's context.
	It("charges what the usage rows hold, however the requests end", func() {
		const budget = 100_000
		e := newTokenEngine(0)
		f := newFleet(e.url, redisAddr, RedisFailureClosed, func(s *Server) {
			s.refsOverride = func(string) []*BackendRef {
				u, err := url.Parse(e.url)
				Expect(err).NotTo(HaveOccurred())
				return []*BackendRef{{Namespace: testTenantNS, Name: "engine", URL: u, Model: testModel, CountsWhileRunning: true}}
			}
		})
		setAll(f, budget, 50, 0)
		freeze(f, testTenant, budget, budget)
		noCount := testutil.ToFloat64(tokenCharges.WithLabelValues(testTenant, "no_count"))
		Expect(ask(f.urls[0], tokenBody("hi", 50, true)).code).To(Equal(http.StatusOK))
		Expect(ask(f.urls[1], tokenBody("hi", 7, false)).code).To(Equal(http.StatusOK))
		Expect(ask(f.urls[2], tokenBody("error", 7, false)).code).To(Equal(http.StatusInternalServerError))
		Expect(ask(f.urls[2], tokenBody("hi", 51, false)).code).To(Equal(http.StatusBadRequest))
		_, err := askTokens(ctx, f.urls[0], testKey, tokenBody("die", 50, true))
		Expect(err).To(HaveOccurred())
		Eventually(func() float64 { return left(f, testTenant) }).Should(BeNumerically("==", budget-60-17))
		Eventually(func() int64 { n, _ := rows(f); return n }).Should(BeNumerically("==", 5))
		// The client leaves in the middle, and the engine's running count says what it got.
		leaving, leave := context.WithCancel(ctx)
		DeferCleanup(leave)
		r, err := postChat(leaving, f.urls[1], tokenBody("count", 50, true))
		Expect(err).NotTo(HaveOccurred())
		_, err = io.ReadFull(r.Body, make([]byte, 200))
		Expect(err).NotTo(HaveOccurred())
		leave()
		_ = r.Body.Close()
		Eventually(func() int64 { n, _ := rows(f); return n }, 10*time.Second).Should(BeNumerically("==", 6))
		_, tokens := rows(f)
		Expect(tokens).To(BeNumerically(">", 60+17+tokenPrompt), "the cancelled stream has no count, so it shows nothing")
		Expect(left(f, testTenant)).To(BeNumerically("==", budget-tokens))
		Expect(testutil.ToFloat64(tokenCharges.WithLabelValues(testTenant, "no_count"))-noCount).To(BeNumerically("==", 2), "the engine error and the broken stream")
	})

	// Mutation that turns this red: charge once per attempt.
	It("charges a request that was sent to a second engine once", func() {
		const budget = 100_000
		silent := newTokenEngine(0)
		second := newTokenEngine(0)
		mute := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			silent.open.Add(1)
			<-r.Context().Done()
		}))
		DeferCleanup(mute.Close)
		f := newFleet("", redisAddr, RedisFailureClosed, func(s *Server) {
			s.backendsOverride = func(string) []*url.URL {
				a, _ := url.Parse(mute.URL)
				b, _ := url.Parse(second.url)
				return []*url.URL{a, b}
			}
			Expect(s.ResendUnanswered(ResendConfig{After: 200 * time.Millisecond, Share: 0.1, Burst: 10})).To(Succeed())
		})
		setAll(f, budget, 50, 0)
		freeze(f, testTenant, budget, budget)
		Expect(ask(f.urls[0], tokenBody("hi", 50, true)).code).To(Equal(http.StatusOK))
		Expect(silent.open.Load()).To(Equal(int32(1)), "the first engine was never asked")
		Expect(left(f, testTenant)).To(BeNumerically("==", budget-60))
		Eventually(func() int64 { _, t := rows(f); return t }).Should(BeNumerically("==", 60))
	})

	// Mutations that turn this red: round the wait down, leave the debt out of it, or send a fixed hint.
	It("admits a client that waits for Retry-After, and not one that comes a second early", func() {
		e := newTokenEngine(0)
		f := newFleet(e.url, redisAddr, RedisFailureClosed, nil)
		// Ten tokens a second, and a debt of twenty-five.
		setAll(f, 600, 0, 0)
		Expect(ask(f.urls[0], tokenBody("hi", 615, true)).code).To(Equal(http.StatusOK))
		a := ask(f.urls[1], tokenBody("hi", 1, true))
		refused := time.Now()
		Expect(a.limited()).To(BeTrue())
		secs, err := strconv.Atoi(a.retry)
		Expect(err).NotTo(HaveOccurred())
		Expect(secs).To(BeNumerically(">=", 2))
		time.Sleep(time.Until(refused.Add(time.Duration(secs-1) * time.Second)))
		Expect(ask(f.urls[2], tokenBody("hi", 1, true)).limited()).To(BeTrue())
		time.Sleep(time.Until(refused.Add(time.Duration(secs) * time.Second)))
		Expect(ask(f.urls[2], tokenBody("hi", 1, true)).code).To(Equal(http.StatusOK))
	})

	// Mutation that turns this red: keep one budget for every tenant.
	It("lets a tenant that spent its budget change nothing for another", func() {
		e := newTokenEngine(0)
		f := newFleet(e.url, redisAddr, RedisFailureClosed, func(s *Server) { addOtherTenant(s) })
		setAll(f, 100_000, 50, 0)
		for _, s := range f.servers {
			setTokenPolicy(s, "other-policy", 100_000, 50, 0)
		}
		freeze(f, testTenant, 0, 100_000)
		// 150 tokens let in three requests of sixty: at 150, at 90 and at 30.
		freeze(f, otherTenant, 150, 100_000)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		var served, limited atomic.Int32
		for i := range 6 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					if a, err := askTokens(ctx, f.urls[i%3], testKey, tokenBody("hi", 50, true)); err == nil && a.limited() {
						limited.Add(1)
					} else {
						served.Add(1)
					}
				}
			})
		}
		var codes []int
		for i := range 5 {
			a, err := askTokens(ctx, f.urls[i%3], otherKey, tokenBody("hi", 50, true))
			Expect(err).NotTo(HaveOccurred())
			codes = append(codes, a.code)
		}
		close(stop)
		wg.Wait()
		Expect(codes).To(Equal([]int{200, 200, 200, 429, 429}))
		Expect(served.Load()).To(BeZero())
		Expect(limited.Load()).NotTo(BeZero())
	})

	// Mutations that turn this red: keep the rate a tenant was first seen with, or go on counting once the field is gone.
	It("applies an edit to the next request", func() {
		e := newTokenEngine(0)
		f := newFleet(e.url, redisAddr, RedisFailureClosed, nil)
		body := tokenBody("hi", 50, true)
		setAll(f, 1, 50, 0)
		Expect(ask(f.urls[0], body).code).To(Equal(http.StatusOK))
		Expect(ask(f.urls[1], body).limited()).To(BeTrue())
		setAll(f, 0, 50, 0)
		Expect(ask(f.urls[1], body).code).To(Equal(http.StatusOK))
		Expect(left(f, testTenant)).To(BeNumerically("~", -59, 1), "a request without a limit was charged")
		setAll(f, 1, 50, 0)
		Expect(ask(f.urls[2], body).limited()).To(BeTrue())
		// A thousand tokens a second pay the debt at once, where one a minute needs an hour.
		setAll(f, 60_000, 50, 0)
		Eventually(func() int { return ask(f.urls[2], body).code }, 5*time.Second, 20*time.Millisecond).Should(Equal(http.StatusOK))
	})

	It("writes nothing to Redis for a policy without the field", func() {
		e := newTokenEngine(0)
		f := newFleet(e.url, redisAddr, RedisFailureClosed, nil)
		setAll(f, 0, 0, 0)
		Expect(ask(f.urls[0], tokenBody("hi", 50, true)).code).To(Equal(http.StatusOK))
		Expect(admin.Keys(ctx, strings.TrimSuffix(f.prefix, ":")+"*").Val()).To(BeEmpty())
	})

	// The same answers requestsPerMinute gives in an outage.
	// Mutations that turn this red: serve uncounted in an outage, or refuse under the local policy.
	It("follows the failure policy while Redis does not answer", func() {
		for _, policy := range []RedisFailurePolicy{RedisFailureLocal, RedisFailureClosed} {
			By(string(policy))
			e := newTokenEngine(0)
			p := newSwitchProxy(redisAddr)
			f := newFleet(e.url, p.addr(), policy, nil)
			setAll(f, 1, 50, 0)
			p.setCut(true)
			lost := testutil.ToFloat64(tokenCharges.WithLabelValues(testTenant, "lost"))
			for _, u := range f.urls {
				a := ask(u, tokenBody("hi", 50, true))
				if policy == RedisFailureClosed {
					Expect(a.code).To(Equal(http.StatusServiceUnavailable))
					Expect(a.body).To(ContainSubstring(`"rate_limit_unavailable"`))
					Expect(a.retry).To(Equal("1"))
					continue
				}
				Expect(a.code).To(Equal(http.StatusOK), "each replica has a budget of its own")
				Expect(ask(u, tokenBody("hi", 50, true)).limited()).To(BeTrue(), "and holds its tenant to it")
			}
			if policy == RedisFailureLocal {
				Expect(testutil.ToFloat64(tokenCharges.WithLabelValues(testTenant, "lost")) - lost).To(BeNumerically("==", 3))
			}
			setAll(f, 0, 50, 0)
			Expect(ask(f.urls[0], tokenBody("hi", 50, true)).code).To(Equal(http.StatusOK), "a tenant without the limit must not need Redis")
		}
	})

	// One failed call keeps a replica off Redis for a while, and what it serves then would be free if the charge waited too.
	// Mutation that turns this red: skip the charge while the breaker is open.
	It("charges the shared budget as soon as Redis answers, also while decisions are still local", func() {
		e := newTokenEngine(0)
		p := newSwitchProxy(redisAddr)
		f := newFleet(e.url, p.addr(), RedisFailureLocal, func(s *Server) { s.tokens.(*redisLimiter).cooldown = time.Hour })
		setAll(f, 100_000, 50, 0)
		freeze(f, testTenant, 100_000, 100_000)
		p.setCut(true)
		Expect(ask(f.urls[0], tokenBody("hi", 50, true)).code).To(Equal(http.StatusOK))
		p.setCut(false)
		Expect(ask(f.urls[0], tokenBody("hi", 50, true)).code).To(Equal(http.StatusOK))
		Expect(left(f, testTenant)).To(BeNumerically("==", 100_000-60), "the first charge met the outage and the second did not")
	})

	// A request can be let in by the replica's own budget while the breaker says that Redis is well, when its failure comes after the recovery.
	// Mutations that turn this red: charge the replica's own budget only when Redis failed, or only while the breaker says so.
	It("charges the replica's own budget also when Redis is well and takes the charge", func() {
		p := newSwitchProxy(redisAddr)
		l := newTestRedisLimiter(p.addr(), uniquePrefix(), RedisFailureLocal, 500*time.Millisecond)
		Expect(l.Charge(ctx, "a", aMinute(600), 1200)).To(Succeed())
		Expect(l.down.Load()).To(BeFalse())
		Expect(admin.HGet(ctx, tokenKey(l.prefix, "a"), "tokens").Float64()).To(BeNumerically("==", -600), "charged once")
		Expect(l.localTokens.budgets["a"].tokens).To(BeNumerically("~", -600, 50), "charged once")
		p.setCut(true)
		allowed, _, err := l.Budget(ctx, "a", aMinute(600))
		Expect(err).NotTo(HaveOccurred())
		Expect(allowed).To(BeFalse(), "the budget that decides in the outage never saw the 1200 tokens")
	})

	// Mutation that turns this red: ask the replica's own budget only when Redis did not answer.
	It("refills the replica's own budget at the rate of an edit that Redis was asked about", func() {
		p := newSwitchProxy(redisAddr)
		l := newTestRedisLimiter(p.addr(), uniquePrefix(), RedisFailureLocal, 500*time.Millisecond)
		now := time.Now()
		l.localTokens.now = func() time.Time { return now }
		old, cut := TokenRate{PerMinute: 600, Policy: "p", Edit: 1}, TokenRate{PerMinute: 60, Policy: "p", Edit: 2}
		Expect(l.Charge(ctx, "a", old, 1200)).To(Succeed())
		_, _, err := l.Budget(ctx, "a", cut)
		Expect(err).NotTo(HaveOccurred())
		now = now.Add(2 * time.Minute)
		p.setCut(true)
		allowed, _, err := l.Budget(ctx, "a", cut)
		Expect(err).NotTo(HaveOccurred())
		Expect(allowed).To(BeFalse(), "a debt of 600 takes ten minutes at 60 and would be paid after one at 600")
	})

	// Mutation that turns this red: write only what an edit or a charge changes.
	It("begins the failure policy when Redis answers and takes no writes", func() {
		l := newTestRedisLimiter(redisAddr, uniquePrefix(), RedisFailureClosed, 500*time.Millisecond)
		_, _, err := l.Budget(ctx, "a", aMinute(600))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(admin.ConfigSet(ctx, "min-replicas-to-write", "0").Err()).To(Succeed()) })
		Expect(admin.ConfigSet(ctx, "min-replicas-to-write", "1").Err()).To(Succeed())
		_, _, err = l.Budget(ctx, "a", aMinute(600))
		Expect(err).To(MatchError(ErrRateLimitUnavailable), "what this budget lets in could not be charged")
	})

	// Mutation that turns this red: leave the waiting for Redis's clock out of the wait.
	It("tells a client to wait also for the time Redis's clock fell back", func() {
		l := newTestRedisLimiter(redisAddr, uniquePrefix(), RedisFailureClosed, 500*time.Millisecond)
		Expect(l.Charge(ctx, "a", aMinute(60), 120)).To(Succeed())
		key := tokenKey(l.prefix, "a")
		ahead := admin.Time(ctx).Val().Add(30 * time.Second).UnixMicro()
		Expect(admin.HSet(ctx, key, "ts", ahead).Err()).To(Succeed())
		_, wait, err := l.Budget(ctx, "a", aMinute(60))
		Expect(err).NotTo(HaveOccurred())
		Expect(wait).To(BeNumerically("~", 90*time.Second, time.Second))
	})

	It("gives a tenant one full minute again when Redis lost its data", func() {
		e := newTokenEngine(0)
		f := newFleet(e.url, redisAddr, RedisFailureClosed, nil)
		setAll(f, 1, 50, 0)
		body := tokenBody("hi", 50, true)
		Expect(ask(f.urls[0], body).code).To(Equal(http.StatusOK))
		Expect(ask(f.urls[1], body).limited()).To(BeTrue())
		Expect(admin.Del(ctx, tokenKey(f.prefix, testTenant)).Err()).To(Succeed())
		Expect(ask(f.urls[1], body).code).To(Equal(http.StatusOK))
		Expect(ask(f.urls[2], body).limited()).To(BeTrue())
	})

	// Both stores keep the same budget, so each rule is asked of both.
	// Every margin is at least two seconds of refill, because Redis's own clock runs on during a spec.
	Describe("the budget's arithmetic", func() {
		type aged struct {
			TokenLimiter
			// age makes time pass for the tenant.
			age func(tenant string, d time.Duration)
		}
		stores := map[string]func() aged{
			"memory": func() aged {
				now := time.Now()
				m := newTokenBudgets()
				m.now = func() time.Time { return now }
				return aged{m, func(_ string, d time.Duration) { now = now.Add(d) }}
			},
			"redis": func() aged {
				l := newTestRedisLimiter(redisAddr, uniquePrefix(), RedisFailureClosed, 500*time.Millisecond)
				return aged{l, func(tenant string, d time.Duration) {
					key := tokenKey(l.prefix, tenant)
					ts, err := admin.HGet(ctx, key, "ts").Int64()
					Expect(err).NotTo(HaveOccurred())
					Expect(admin.HSet(ctx, key, "ts", ts-d.Microseconds()).Err()).To(Succeed())
				}}
			},
		}
		for name, build := range stores {
			has := func(l TokenLimiter, tenant string, perMinute int32) (bool, time.Duration) {
				GinkgoHelper()
				ok, wait, err := l.Budget(ctx, tenant, aMinute(perMinute))
				Expect(err).NotTo(HaveOccurred())
				return ok, wait
			}
			charge := func(l TokenLimiter, tenant string, perMinute int32, n int64) {
				GinkgoHelper()
				Expect(l.Charge(ctx, tenant, aMinute(perMinute), n)).To(Succeed())
			}
			expect := func(l TokenLimiter, tenant string, perMinute int32, want bool, why string) {
				GinkgoHelper()
				ok, _ := has(l, tenant, perMinute)
				Expect(ok).To(Equal(want), why)
			}

			// Mutations that turn this red: stop a debt at zero, or report a wait that leaves the debt out.
			It("carries a debt and says when it is paid: "+name, func() {
				l := build()
				expect(l, "a", 600, true, "a new tenant has a full minute")
				charge(l, "a", 600, 900)
				ok, wait := has(l, "a", 600)
				Expect(ok).To(BeFalse())
				Expect(wait).To(BeNumerically("~", 30*time.Second, 500*time.Millisecond))
				expect(l, "b", 600, true, "another tenant owes nothing")
				l.age("a", 28*time.Second)
				expect(l, "a", 600, false, "two seconds early")
				l.age("a", 2*time.Second+time.Millisecond)
				expect(l, "a", 600, true, "after the wait")
			})
			// Mutation that turns this red: let the budget grow past one minute.
			It("never holds more than one minute: "+name, func() {
				l := build()
				charge(l, "a", 600, 1)
				l.age("a", 50*time.Second)
				charge(l, "a", 600, 630)
				expect(l, "a", 600, false, "idle time was saved up")
			})
			// Mutation that turns this red: refill the time before an edit at the new rate.
			It("refills the time before an edit at the old rate: "+name, func() {
				l := build()
				charge(l, "a", 600, 600)
				l.age("a", 30*time.Second)
				expect(l, "a", 6000, true, "half a minute at the old rate is 300 tokens")
				charge(l, "a", 6000, 600)
				expect(l, "a", 6000, false, "the half minute was paid at the new rate")
			})
			// Mutation that turns this red: keep the tokens above a lowered rate.
			It("cuts the budget to a lowered rate: "+name, func() {
				l := build()
				charge(l, "a", 6000, 1)
				expect(l, "a", 600, true, "")
				charge(l, "a", 600, 630)
				expect(l, "a", 600, false, "the old minute outlived the edit")
			})
			// A question can wait for the store, or for its lock, while another one puts an edit into force.
			// Mutations that turn this red: let an older edit of a question or a charge replace a newer one, answer it at its own rate, or refuse the first edit of a policy made anew.
			It("keeps the newer edit when an older question comes late: "+name, func() {
				l := build()
				ask := func(r TokenRate) (bool, time.Duration) {
					GinkgoHelper()
					ok, wait, err := l.Budget(ctx, "a", r)
					Expect(err).NotTo(HaveOccurred())
					return ok, wait
				}
				before, edit := TokenRate{PerMinute: 6000, Policy: "p", Edit: 3}, TokenRate{PerMinute: 60, Policy: "p", Edit: 4}
				ask(before)
				Expect(l.Charge(ctx, "a", before, 1)).To(Succeed())
				ask(edit)
				Expect(l.Charge(ctx, "a", before, 120)).To(Succeed())
				ok, wait := ask(before)
				Expect(ok).To(BeFalse())
				Expect(wait).To(BeNumerically("~", time.Minute, 2*time.Second), "a debt of 60 takes a minute at the rate in force")
				l.age("a", 30*time.Second)
				_, wait = ask(edit)
				Expect(wait).To(BeNumerically("~", 30*time.Second, 2*time.Second), "the time since refilled at the old rate")
				_, wait = ask(TokenRate{PerMinute: 30, Policy: "another", Edit: 1})
				Expect(wait).To(BeNumerically("~", time.Minute, 4*time.Second), "a policy made anew starts its edits again")
			})
			// The request was let in by a replica's own budget, and the shared one has not heard of the edit when the charge comes.
			// Mutation that turns this red: leave the edit out of a charge.
			It("cuts the budget to the edit a charge brings before it takes the tokens: "+name, func() {
				l := build()
				_, _, err := l.Budget(ctx, "a", TokenRate{PerMinute: 6000, Policy: "p", Edit: 1})
				Expect(err).NotTo(HaveOccurred())
				edit := TokenRate{PerMinute: 60, Policy: "p", Edit: 2}
				Expect(l.Charge(ctx, "a", edit, 120)).To(Succeed())
				_, wait, err := l.Budget(ctx, "a", edit)
				Expect(err).NotTo(HaveOccurred())
				Expect(wait).To(BeNumerically("~", time.Minute, 2*time.Second), "a full minute of 60 less 120")
			})
			// Mutation that turns this red: leave out an edit that names the rate in force already.
			It("records an edit that brings the rate in force back: "+name, func() {
				l := build()
				first, raised, back := TokenRate{PerMinute: 60, Policy: "p", Edit: 1}, TokenRate{PerMinute: 6000, Policy: "p", Edit: 2}, TokenRate{PerMinute: 60, Policy: "p", Edit: 3}
				Expect(l.Charge(ctx, "a", first, 120)).To(Succeed())
				for _, r := range []TokenRate{back, raised} {
					_, _, err := l.Budget(ctx, "a", r)
					Expect(err).NotTo(HaveOccurred())
				}
				l.age("a", 30*time.Second)
				_, wait, err := l.Budget(ctx, "a", back)
				Expect(err).NotTo(HaveOccurred())
				Expect(wait).To(BeNumerically("~", 30*time.Second, 2*time.Second), "the edit in between came late and refilled at its rate")
			})
		}
		// Mutations that turn this red: write nothing for a question that finds no key, or let the key expire.
		It("keeps the edit in force in Redis for as long as Redis keeps its data", func() {
			l := newTestRedisLimiter(redisAddr, uniquePrefix(), RedisFailureClosed, 500*time.Millisecond)
			_, _, err := l.Budget(ctx, "a", TokenRate{PerMinute: 60, Policy: "p", Edit: 2})
			Expect(err).NotTo(HaveOccurred())
			key := tokenKey(l.prefix, "a")
			Expect(admin.PTTL(ctx, key).Val()).To(Equal(time.Duration(-1)), "-1 is a key without an expiry")
			_, _, err = l.Budget(ctx, "a", TokenRate{PerMinute: 6000, Policy: "p", Edit: 1})
			Expect(err).NotTo(HaveOccurred())
			Expect(admin.HMGet(ctx, key, "tpm", "edit").Val()).To(Equal([]any{"60", "2"}))
		})
		// The stored time is ahead here, as after Redis's clock stepped back, so no refill cuts the budget in place of the edit.
		// Mutation that turns this red: leave the cut out of the script's edit.
		It("cuts a Redis budget to a lowered rate at the edit itself", func() {
			l := newTestRedisLimiter(redisAddr, uniquePrefix(), RedisFailureClosed, 500*time.Millisecond)
			key := tokenKey(l.prefix, "a")
			Expect(admin.HSet(ctx, key, "tokens", 6000, "ts", time.Now().Add(time.Hour).UnixMicro(), "tpm", 6000).Err()).To(Succeed())
			_, _, err := l.Budget(ctx, "a", aMinute(600))
			Expect(err).NotTo(HaveOccurred())
			Expect(admin.HGet(ctx, key, "tokens").Float64()).To(BeNumerically("==", 600))
		})
		// The largest count a usage row can hold, at the lowest rate, takes two centuries to pay.
		It("survives the largest debt at the lowest rate", func() {
			for name, build := range stores {
				l := build()
				for range 5 {
					Expect(l.Charge(ctx, "a", aMinute(1), 2*usage.MaxTokens)).To(Succeed(), name)
				}
				ok, wait, err := l.Budget(ctx, "a", aMinute(1))
				Expect(err).NotTo(HaveOccurred(), name)
				Expect(ok).To(BeFalse(), name)
				Expect(wait).To(Equal(maxTokenWait), name)
			}
		})
	})

	// Mutation that turns this red: keep both under one key, or put the tokens under a name some tenant's requests could have.
	It("keeps the tokens of a tenant apart from any tenant's request bucket", func() {
		Expect(tokenKey(DefaultRedisKeyPrefix, "a")).NotTo(HavePrefix(DefaultRedisKeyPrefix))
		Expect(tokenKey(DefaultRedisKeyPrefix, "a")).NotTo(Equal(tokenKey(DefaultRedisKeyPrefix, "b")))
	})

	// Without the colon the request bucket of a tenant named ".tokens:a" is the token budget of the tenant a.
	// Mutation that turns this red: accept a prefix that does not end in a colon.
	It("refuses a key prefix that leaves no room between the two", func() {
		cfg := RedisRateLimitConfig{Addr: "x:1", KeyPrefix: "app", Timeout: time.Second, FailurePolicy: RedisFailureLocal}
		Expect("app" + ".tokens:a").To(Equal(tokenKey("app", "a")))
		Expect(cfg.Validate()).To(MatchError(ContainSubstring("must end in a colon")))
		cfg.KeyPrefix = "app:"
		Expect(cfg.Validate()).To(Succeed())
	})
})

var _ = Describe("the token budgets one process keeps", func() {
	// A call from before an edit can come at any time after it, also when the budget has long been full.
	// Mutation that turns this red: forget a full budget after a while.
	It("keeps the edit in force of a tenant that has been away", func() {
		now := time.Now()
		m := newTokenBudgets()
		m.now = func() time.Time { return now }
		_, _, _ = m.Budget(context.Background(), "a", TokenRate{PerMinute: 60, Policy: "p", Edit: 2})
		now = now.Add(24 * time.Hour)
		_, _, _ = m.Budget(context.Background(), "b", aMinute(60))
		_, _, _ = m.Budget(context.Background(), "a", TokenRate{PerMinute: 6000, Policy: "p", Edit: 1})
		Expect(m.budgets["a"].rate.PerMinute).To(Equal(int32(60)))
	})
})
