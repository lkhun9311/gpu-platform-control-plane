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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
)

var _ = Describe("ParseInflightLimits", func() {
	It("reads named tenants and the * default", func() {
		l, err := ParseInflightLimits("tenant-cap=20, *=4096")
		Expect(err).NotTo(HaveOccurred())
		Expect(l.For("tenant-cap")).To(Equal(20))
		Expect(l.For("anyone")).To(Equal(4096))
		Expect(l.Enabled()).To(BeTrue())
	})

	It("caps nobody when empty, and a named tenant at zero is uncapped", func() {
		l, err := ParseInflightLimits("")
		Expect(err).NotTo(HaveOccurred())
		Expect(l.Enabled()).To(BeFalse())
		l, err = ParseInflightLimits("a=0")
		Expect(err).NotTo(HaveOccurred())
		Expect(l.Enabled()).To(BeFalse())
		Expect(l.For("a")).To(BeZero())
	})

	// A typo must stop the gateway: each of these would otherwise leave a tenant uncapped without saying so.
	DescribeTable("refuses", func(in string) {
		_, err := ParseInflightLimits(in)
		Expect(err).To(HaveOccurred())
	},
		Entry("no =", "tenant-cap"),
		Entry("an empty name", "=5"),
		Entry("a negative cap", "a=-1"),
		Entry("a word for a cap", "a=ten"),
		Entry("a tenant twice", "a=1,a=2"),
		Entry("the default twice", "*=1,*=2"),
	)
})

var _ = Describe("the memory in-flight store", func() {
	// Mutation that turns this red: compare with > instead of >=, which admits one over the cap.
	It("admits up to the cap and frees a slot on release, once", func() {
		m := newMemoryInflight()
		ctx := context.Background()
		var leases []InflightLease
		for range 3 {
			l, out, _, err := m.Acquire(ctx, "t", 3)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(Equal(inflightAdmitted))
			leases = append(leases, l)
		}
		_, out, _, _ := m.Acquire(ctx, "t", 3)
		Expect(out).To(Equal(inflightFull))
		leases[0].Release()
		leases[0].Release()
		_, out, _, _ = m.Acquire(ctx, "t", 3)
		Expect(out).To(Equal(inflightAdmitted))
		_, out, _, _ = m.Acquire(ctx, "t", 3)
		Expect(out).To(Equal(inflightFull), "a second Release of one lease freed a second slot")
	})
})

// stubInflight answers every Acquire the same way, standing for a Redis that is down or recovering.
type stubInflight struct {
	out  inflightOutcome
	wait time.Duration
	err  error
}

func (f stubInflight) Acquire(context.Context, string, int) (InflightLease, inflightOutcome, time.Duration, error) {
	return noLease{}, f.out, f.wait, f.err
}

// lostLease is a reservation the test can declare lost while its request streams.
type lostLease struct {
	lost     chan struct{}
	released atomic.Int32
}

func (l *lostLease) Lost() <-chan struct{} { return l.lost }
func (l *lostLease) Release()              { l.released.Add(1) }

type leaseOnce struct{ l InflightLease }

func (f leaseOnce) Acquire(context.Context, string, int) (InflightLease, inflightOutcome, time.Duration, error) {
	return f.l, inflightAdmitted, 0, nil
}

var _ = Describe("the in-flight cap in the pipeline", func() {
	const frame = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"
	body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
	send := func(url string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		// Bounded, so a mutation that leaves a stream open fails the spec instead of hanging the suite.
		return (&http.Client{Timeout: 10 * time.Second}).Do(req)
	}
	// gatewayFor serves the handler behind a real server, because the abort a lost lease causes only shows there.
	gatewayFor := func(upstream http.HandlerFunc, configure func(*Server)) string {
		up := httptest.NewServer(upstream)
		DeferCleanup(up.Close)
		s := newAdmissionServer(up.URL, tierStandard, AdmissionOff, nil)
		configure(s)
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(gw.Close)
		return gw.URL
	}

	// Mutations that turn this red: skip acquireInflight, or release before the response ends.
	It("refuses a second concurrent request at cap 1 with 429 inflight_limited, and admits once the first ends", func() {
		release := make(chan struct{})
		var releaseOnce sync.Once
		free := func() { releaseOnce.Do(func() { close(release) }) }
		var reached atomic.Int32
		url := gatewayFor(func(w http.ResponseWriter, _ *http.Request) {
			reached.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame))
			w.(http.Flusher).Flush()
			<-release
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		}, func(s *Server) {
			_, err := s.InitInflightLimiter(InflightLimits{Default: 1}, nil)
			Expect(err).NotTo(HaveOccurred())
		})
		// Registered after the servers, so it runs before their Close, which would otherwise wait on a held handler forever.
		DeferCleanup(free)
		first, err := send(url)
		Expect(err).NotTo(HaveOccurred())
		Expect(first.StatusCode).To(Equal(http.StatusOK))
		second, err := send(url)
		Expect(err).NotTo(HaveOccurred())
		Expect(second.StatusCode).To(Equal(http.StatusTooManyRequests))
		b, _ := io.ReadAll(second.Body)
		Expect(string(b)).To(ContainSubstring(`"inflight_limited"`))
		free()
		_, err = io.ReadAll(first.Body)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() int {
			r, err := send(url)
			Expect(err).NotTo(HaveOccurred())
			_, _ = io.ReadAll(r.Body)
			return r.StatusCode
		}).Should(Equal(http.StatusOK), "the first request's slot never came back")
		Expect(reached.Load()).To(Equal(int32(2)), "the refused request reached the backend")
	})

	// A store that cannot decide is fail-closed, and a store recovering from lost data refuses with a retry hint.
	// Mutations that turn this red: serve on an error, or answer either with 429.
	DescribeTable("refuses with 503 when the store cannot admit", func(store stubInflight, code string) {
		var reached atomic.Int32
		url := gatewayFor(func(w http.ResponseWriter, _ *http.Request) { reached.Add(1) }, func(s *Server) {
			s.inflight, s.inflightLimits = store, InflightLimits{Default: 5}
		})
		r, err := send(url)
		Expect(err).NotTo(HaveOccurred())
		b, _ := io.ReadAll(r.Body)
		Expect(r.StatusCode).To(Equal(http.StatusServiceUnavailable))
		Expect(string(b)).To(ContainSubstring(`"` + code + `"`))
		Expect(r.Header.Get("Retry-After")).NotTo(BeEmpty())
		Expect(reached.Load()).To(BeZero())
	},
		Entry("unavailable", stubInflight{err: errors.New("dial refused")}, "inflight_unavailable"),
		Entry("recovering", stubInflight{out: inflightRecovering, wait: 3 * time.Second}, "inflight_recovering"),
	)

	// A request whose reservation is lost stops, because its slot may already be another request's.
	// Mutations that turn this red: ignore Lost, or classify the cut as the upstream's.
	It("ends a stream whose reservation is lost, names the cause, and still releases", func() {
		lease := &lostLease{lost: make(chan struct{})}
		started := make(chan struct{})
		url := gatewayFor(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame))
			w.(http.Flusher).Flush()
			close(started)
			<-r.Context().Done()
		}, func(s *Server) {
			s.inflight, s.inflightLimits = leaseOnce{l: lease}, InflightLimits{Default: 5}
		})
		before := testutil.ToFloat64(responsesCutShort.WithLabelValues(testTenant, testModel, cutShortLease))
		r, err := send(url)
		Expect(err).NotTo(HaveOccurred())
		<-started
		close(lease.lost)
		b, readErr := io.ReadAll(r.Body)
		Expect(readErr).To(HaveOccurred(), "the client must see the stream break")
		Expect(string(b)).To(ContainSubstring(cutShortLease))
		Expect(testutil.ToFloat64(responsesCutShort.WithLabelValues(testTenant, testModel, cutShortLease)) - before).To(Equal(1.0))
		Eventually(lease.released.Load).Should(Equal(int32(1)))
	})
})

var _ = Describe("the Redis in-flight store against a real Redis", Ordered, func() {
	var redisAddr string
	var admin *redis.Client
	ctx := context.Background()

	BeforeAll(func() {
		// Configured as the store requires, so CheckServer accepts it as it accepts the study's Redis.
		c, err := testcontainers.Run(ctx, redisTestImage,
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

	store := func(addr, prefix string, ttl time.Duration) *redisInflight {
		r, err := newRedisInflight(RedisInflightConfig{Addr: addr, KeyPrefix: prefix, Timeout: 100 * time.Millisecond, LeaseTTL: ttl})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(r.Close)
		return r
	}
	// warm passes the hold a fresh prefix starts with, as a gateway's first TTL after Redis starts does.
	warm := func(prefix string) {
		Expect(admin.Set(ctx, prefix+"hold", "0", 0).Err()).To(Succeed())
	}
	held := func(prefix, tenant string) int64 {
		n, err := admin.ZCard(ctx, prefix+"t:"+tenant).Result()
		Expect(err).NotTo(HaveOccurred())
		return n
	}

	// The property the store exists for: three replicas share one cap.
	// Mutations that turn this red: key the set per store instance (150 admitted), or count and add in two calls.
	It("admits exactly the cap across three stores racing for it", func() {
		prefix := uniquePrefix()
		warm(prefix)
		stores := []*redisInflight{store(redisAddr, prefix, 5*time.Second), store(redisAddr, prefix, 5*time.Second), store(redisAddr, prefix, 5*time.Second)}
		var admitted, failed atomic.Int64
		var mu sync.Mutex
		var leases []InflightLease
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, s := range stores {
			for range 50 {
				wg.Go(func() {
					<-start
					l, out, _, err := s.Acquire(ctx, "t", 50)
					if err != nil {
						failed.Add(1)
						return
					}
					if out == inflightAdmitted {
						admitted.Add(1)
						mu.Lock()
						leases = append(leases, l)
						mu.Unlock()
					}
				})
			}
		}
		close(start)
		wg.Wait()
		Expect(failed.Load()).To(BeZero(), "a call failed, so the count is not the shared store's")
		Expect(admitted.Load()).To(Equal(int64(50)))
		Expect(held(prefix, "t")).To(Equal(int64(50)))
		for _, l := range leases {
			l.Release()
		}
		Expect(held(prefix, "t")).To(BeZero(), "a release left its reservation behind")
	})

	// A fresh or wiped Redis refuses for one TTL, so a request admitted before the wipe is not double-counted out.
	// Mutation that turns this red: drop the hold, so the first acquire after a wipe is admitted.
	It("refuses for one TTL on a Redis that lost its data, and re-asserts a live lease inside it", func() {
		prefix := uniquePrefix()
		ttl := 1500 * time.Millisecond
		warm(prefix)
		a, b := store(redisAddr, prefix, ttl), store(redisAddr, prefix, ttl)
		live, out, _, err := a.Acquire(ctx, "t", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(inflightAdmitted))
		DeferCleanup(live.Release)
		// Everything this store wrote is gone, as after a restart without persistence.
		Expect(admin.Del(ctx, prefix+"hold", prefix+"t:t").Err()).To(Succeed())
		_, out, wait, err := b.Acquire(ctx, "t", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(inflightRecovering))
		Expect(wait).To(BeNumerically(">", 0))
		// Within the hold the live lease's renewal puts it back, so after the hold the cap is already spent.
		Eventually(func() int64 { return held(prefix, "t") }, ttl, 50*time.Millisecond).Should(Equal(int64(1)),
			"the live lease was never re-asserted")
		time.Sleep(ttl)
		_, out, _, err = b.Acquire(ctx, "t", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(inflightFull), "the wipe let a second request in beside the live one")
		Consistently(live.Lost(), 2*ttl/3).ShouldNot(BeClosed(), "a re-asserted lease was declared lost")
	})

	// A holder cut off from Redis must stop before Redis could hand its slot to someone else.
	// Cut before any renewal, the acquire's deadline decides; cut after one, the renewal's does.
	// Mutations that turn this red: drop the margin from either deadline, or start it from the reply.
	DescribeTable("loses a lease it cannot renew while Redis still holds it, and the slot returns after the TTL", func(renewFirst bool) {
		prefix := uniquePrefix()
		ttl := 1200 * time.Millisecond
		warm(prefix)
		p := newSwitchProxy(redisAddr)
		cutOff := store(p.addr(), prefix, ttl)
		other := store(redisAddr, prefix, ttl)
		l, out, _, err := cutOff.Acquire(ctx, "t", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(inflightAdmitted))
		if renewFirst {
			first, err := admin.ZScore(ctx, prefix+"t:t", l.(*redisLease).member).Result()
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() float64 {
				sc, _ := admin.ZScore(ctx, prefix+"t:t", l.(*redisLease).member).Result()
				return sc
			}, ttl, 20*time.Millisecond).Should(BeNumerically(">", first), "the holder never renewed")
		}
		p.cut.Store(true)
		p.dropAll()
		Eventually(l.Lost(), 2*ttl).Should(BeClosed())
		// At the moment the holder stopped, Redis must still count it, or there was a window with the slot double-held.
		score, err := admin.ZScore(ctx, prefix+"t:t", l.(*redisLease).member).Result()
		Expect(err).NotTo(HaveOccurred(), "Redis expired the lease before its holder stopped")
		t, err := admin.Time(ctx).Result()
		Expect(err).NotTo(HaveOccurred())
		Expect(score).To(BeNumerically(">", float64(t.UnixMicro())), "Redis expired the lease before its holder stopped")
		_, out, _, _ = other.Acquire(ctx, "t", 1)
		Expect(out).To(Equal(inflightFull))
		Eventually(func() inflightOutcome {
			_, o, _, _ := other.Acquire(ctx, "t", 1)
			return o
		}, 2*ttl, 50*time.Millisecond).Should(Equal(inflightAdmitted), "a dead holder's slot never came back")
		l.Release()
	},
		Entry("before any renewal", false),
		Entry("after a renewal", true),
	)

	// Fail-closed: no answer from Redis is an error, which the handler answers with 503.
	It("returns an error when Redis does not answer", func() {
		prefix := uniquePrefix()
		p := newSwitchProxy(redisAddr)
		p.cut.Store(true)
		_, _, _, err := store(p.addr(), prefix, 2*time.Second).Acquire(ctx, "t", 1)
		Expect(err).To(HaveOccurred())
	})

	// A replica's call must never shorten the set's life under a reservation that lasts longer than its own.
	// Mutation that turns this red: expire the set by the caller's TTL (PEXPIRE ttl) instead of by its latest score.
	It("keeps the tenant set alive until its latest reservation expires", func() {
		prefix := uniquePrefix()
		warm(prefix)
		now, err := admin.Time(ctx).Result()
		Expect(err).NotTo(HaveOccurred())
		// A reservation 60 s out stands for one whose holder's deadline lies far beyond this caller's TTL.
		Expect(admin.ZAdd(ctx, prefix+"t:t", redis.Z{Score: float64(now.Add(60 * time.Second).UnixMicro()), Member: "far"}).Err()).
			To(Succeed())
		l, out, _, err := store(redisAddr, prefix, 2*time.Second).Acquire(ctx, "t", 5)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(inflightAdmitted))
		DeferCleanup(l.Release)
		left, err := admin.PTTL(ctx, prefix+"t:t").Result()
		Expect(err).NotTo(HaveOccurred())
		Expect(left).To(BeNumerically(">", 55*time.Second), "the set would expire under the far reservation")
	})

	// One TTL across replicas, because the recovery hold is as long as the TTL of whichever replica found Redis empty.
	// Mutations that turn this red: drop the TTL record from the acquire script, or from CheckServer.
	It("refuses a replica whose lease TTL differs from the one Redis records", func() {
		prefix := uniquePrefix()
		warm(prefix)
		first := store(redisAddr, prefix, 2*time.Second)
		l, out, _, err := first.Acquire(ctx, "t", 5)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(inflightAdmitted))
		DeferCleanup(l.Release)
		other := store(redisAddr, prefix, 3*time.Second)
		_, _, _, err = other.Acquire(ctx, "t", 5)
		Expect(err).To(MatchError(ContainSubstring("lease TTL")))
		_, err = other.CheckServer(ctx)
		Expect(err).To(MatchError(ContainSubstring("one TTL")))
		_, err = first.CheckServer(ctx)
		Expect(err).NotTo(HaveOccurred())
	})

	// A reply that lands after the holder's deadline must not keep a lease Redis may already have given away.
	// The first renewal fails, so the second starts close to the deadline, and Redis answers it late.
	// Mutations that turn this red: bound the renewal by the call timeout alone, or accept a reply after the deadline.
	It("does not let a late renewal reply extend a lease past its deadline", func() {
		prefix := uniquePrefix()
		warm(prefix)
		p := newSwitchProxy(redisAddr)
		r, err := newRedisInflight(RedisInflightConfig{Addr: p.addr(), KeyPrefix: prefix, Timeout: 220 * time.Millisecond,
			LeaseTTL: time.Second})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(r.Close)
		l, out, _, err := r.Acquire(ctx, "t", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(inflightAdmitted))
		DeferCleanup(l.Release)
		// The deadline is 780 ms after the acquire, with renewals due at about 333 and 666 ms.
		p.cut.Store(true)
		p.dropAll()
		time.Sleep(500 * time.Millisecond)
		p.cut.Store(false)
		// A pooled connection made now, without delay, leaves the late renewal one delayed round trip.
		Expect(r.client.Ping(ctx).Err()).To(Succeed())
		// Loaded beforehand, so the renewal is one EVALSHA rather than a NOSCRIPT answer and a second call.
		Expect(renewScript.Load(ctx, admin).Err()).To(Succeed())
		p.delay.Store(int64(150 * time.Millisecond))
		Eventually(l.Lost(), 600*time.Millisecond).Should(BeClosed(), "a renewal answered after the deadline kept the lease")
	})

	// The recovery hold sees only a Redis that lost everything, so one that can restore or evict part of its data is refused.
	// Mutation that turns this red: skip the configuration in CheckServer.
	It("refuses a Redis that persists or evicts, and accepts one that does neither", func() {
		orig, err := admin.ConfigGet(ctx, "*").Result()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			for _, k := range []string{"save", "appendonly", "maxmemory-policy"} {
				Expect(admin.ConfigSet(ctx, k, orig[k]).Err()).To(Succeed())
			}
		})
		r := store(redisAddr, uniquePrefix(), 2*time.Second)
		set := func(save, aof, policy string) {
			Expect(admin.ConfigSet(ctx, "save", save).Err()).To(Succeed())
			Expect(admin.ConfigSet(ctx, "appendonly", aof).Err()).To(Succeed())
			Expect(admin.ConfigSet(ctx, "maxmemory-policy", policy).Err()).To(Succeed())
		}
		set("", "no", "noeviction")
		warning, err := r.CheckServer(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(warning).To(BeEmpty())
		for _, bad := range [][3]string{{"3600 1", "no", "noeviction"}, {"", "yes", "noeviction"}, {"", "no", "allkeys-lru"}} {
			set(bad[0], bad[1], bad[2])
			_, err = r.CheckServer(ctx)
			Expect(err).To(HaveOccurred(), "accepted save %q appendonly %q policy %q", bad[0], bad[1], bad[2])
		}
		// A Redis that cannot be reached is a warning, not a refusal, since every request is refused while it is down.
		cut := newSwitchProxy(redisAddr)
		cut.cut.Store(true)
		warning, err = store(cut.addr(), uniquePrefix(), 2*time.Second).CheckServer(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(warning).To(ContainSubstring("could not read"))
	})

	It("refuses a TTL the renewal cadence could not keep", func() {
		_, err := newRedisInflight(RedisInflightConfig{Addr: "x:1", KeyPrefix: "p", Timeout: 300 * time.Millisecond, LeaseTTL: time.Second})
		Expect(err).To(HaveOccurred())
	})
})
