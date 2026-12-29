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
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// latencyFamilies are the four histograms a served request observes.
var latencyFamilies = []string{
	metricPrefix + "request_duration_seconds",
	metricPrefix + "time_to_first_byte_seconds",
	metricPrefix + "time_to_first_content_seconds",
	metricPrefix + "inter_chunk_gap_seconds",
}

// latencySeries counts the time series the four latency histograms expose now, as a scrape would return them.
// A histogram child is one series per bucket, one for +Inf, and its sum and count.
func latencySeries(t *testing.T) int {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*dto.MetricFamily{}
	for _, f := range families {
		byName[f.GetName()] = f
	}
	series := 0
	for _, name := range latencyFamilies {
		for _, m := range byName[name].GetMetric() {
			series += len(m.GetHistogram().GetBucket()) + 3
		}
	}
	return series
}

// manyTenantServer is a gateway with tenants tenants, each with its own key and policy, all served one model by upstream.
func manyTenantServer(t *testing.T, tenants int, model, upstream string) *Server {
	t.Helper()
	keys := map[string][]byte{}
	objs := []client.Object{newInfD("series", testTenantNS, model, 8080, time.Now())}
	for i := range tenants {
		tenant := fmt.Sprintf("series-tenant-%04d", i)
		keys[HashedKeyEntry(fmt.Sprintf("series-key-%04d", i))] = []byte(tenant)
		objs = append(objs, &platformv1.GPUQuotaPolicy{ObjectMeta: metav1.ObjectMeta{Name: tenant},
			Spec: platformv1.GPUQuotaPolicySpec{Tenant: tenant, TargetNamespace: testTenantNS,
				RateLimit: &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 60, Burst: 5}}})
	}
	objs = append(objs, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: testSecret, Namespace: testGatewayNS}, Data: keys})
	cl := fake.NewClientBuilder().WithScheme(plainScheme(t)).
		WithIndex(&platformv1.InferenceDeployment{}, ModelNameIndex, func(o client.Object) []string {
			return []string{o.(*platformv1.InferenceDeployment).Spec.Model.Name}
		}).
		WithIndex(&platformv1.GPUQuotaPolicy{}, PolicyTenantIndex, PolicyTenantIndexer).
		WithObjects(objs...).Build()
	s := &Server{Client: cl, Namespace: testGatewayNS, APIKeySecret: testSecret, buckets: newBucketRegistry()}
	u, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	s.backendOverride = func(string) *url.URL { return u }
	s.markReady()
	return s
}

// TestLatencySeriesGrowWithModelsNotTenants reports how many latency series one replica exposes after each of
// many tenants has had one streamed answer from one model, and holds that number to one model's worth.
//
// The four histograms have 11, 12, 12 and 14 buckets, and each child adds its +Inf bucket, sum and count: 61 series.
// Mutation that turns this red: label any of the four by tenant again.
//
// Every request goes through the gateway's own handler, so the series are the ones a scrape would show.
// The count is the difference the requests made, because the registry is shared with the other tests of this package.
func TestLatencySeriesGrowWithModelsNotTenants(t *testing.T) {
	const tenants = 1000
	const model = "series-model"
	up := sseUpstream(http.StatusOK, "text/event-stream", []sseStep{
		{0, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"},
		{0, "data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\n"},
		{0, "data: [DONE]\n\n"},
	})
	defer up.Close()
	s := manyTenantServer(t, tenants, model, up.URL)
	h := s.Handler()

	before := latencySeries(t)
	for i := range tenants {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","stream":true}`))
		r.Header.Set("Authorization", fmt.Sprintf("Bearer series-key-%04d", i))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)
		if rr.Code != http.StatusOK {
			t.Fatalf("tenant %d was answered %d: %s", i, rr.Code, rr.Body.String())
		}
	}
	added := latencySeries(t) - before
	s.buckets.mu.Lock()
	limiters := len(s.buckets.buckets)
	s.buckets.mu.Unlock()
	t.Logf("SERIES | %d tenants, 1 model, one streamed answer each | latency series added: %d | rate limiter entries held: %d",
		tenants, added, limiters)
	if added != 61 {
		t.Errorf("%d tenants on one model added %d latency series, want the 61 of one model", tenants, added)
	}
}

// fakeClock is a clock a test moves by hand.
type fakeClock struct{ at time.Time }

func (c *fakeClock) now() time.Time          { return c.at }
func (c *fakeClock) advance(d time.Duration) { c.at = c.at.Add(d) }

// A registry that forgets idle tenants must decide every request as one that forgets nothing does.
// The one that forgets nothing is a plain limiter per tenant, driven with the same clock.
// The schedule is drawn from a fixed seed and mixes bursts with waits shorter and longer than a refill, so tenants
// are forgotten both full and, were the rule wrong, part full.
// Mutations that turn this red: forget a bucket that is half full, or forget every bucket at each sweep.
func TestForgettingIdleTenantsChangesNoDecision(t *testing.T) {
	clock := &fakeClock{at: time.Unix(1_800_000_000, 0)}
	b := newBucketRegistry()
	b.now = clock.now
	// Six a minute with a burst of five: a drained bucket is full again after fifty seconds.
	rl := &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 6, Burst: 5}
	reference := map[string]*rate.Limiter{}
	rng := rand.New(rand.NewPCG(20261229, 6))
	forgotten, refused := 0, 0
	for step := range 20000 {
		tenant := fmt.Sprintf("t%d", rng.IntN(8))
		switch rng.IntN(60) {
		case 0:
			clock.advance(time.Duration(rng.IntN(200)) * time.Second)
		case 1, 2, 3, 4, 5, 6:
			clock.advance(time.Duration(rng.IntN(3000)) * time.Millisecond)
		}
		ref := reference[tenant]
		if ref == nil {
			ref = rate.NewLimiter(rate.Limit(float64(rl.RequestsPerMinute)/60), int(rl.Burst))
			reference[tenant] = ref
		}
		before := len(b.buckets)
		want := ref.AllowN(clock.at, 1)
		got, _ := b.Reserve(tenant, rl)
		if got != want {
			t.Fatalf("step %d, tenant %s: the registry said %v and a limiter that forgets nothing said %v", step, tenant, got, want)
		}
		if len(b.buckets) < before {
			forgotten += before - len(b.buckets)
		}
		if !want {
			refused++
		}
	}
	// A schedule that never forgot anyone, or never refused, would have compared nothing.
	t.Logf("the schedule forgot %d buckets and refused %d of 20000 requests", forgotten, refused)
	if forgotten < 50 || refused < 1000 {
		t.Fatalf("the schedule forgot %d buckets and refused %d requests, so it does not cover the rule", forgotten, refused)
	}
}

// A tenant that drained its bucket and stays away for less than a refill is still held to what is left.
// The sweep runs in that time, so a rule that forgot by time away alone would hand back a full burst here.
// Mutation that turns this red: forget every bucket a sweep finds, whatever it holds.
func TestATenantGainsNoTokensByGoingIdle(t *testing.T) {
	clock := &fakeClock{at: time.Unix(1_800_000_000, 0)}
	b := newBucketRegistry()
	b.now = clock.now
	// One a minute with a burst of five: a drained bucket needs five minutes to fill.
	rl := &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 1, Burst: 5}
	for i := range 5 {
		if ok, _ := b.Reserve("drained", rl); !ok {
			t.Fatalf("request %d of the burst was refused", i)
		}
	}
	// Two sweeps pass while the bucket holds two tokens of five.
	for range 2 {
		clock.advance(idleSweepEvery)
		b.Reserve("another", rl)
	}
	if _, held := b.buckets["drained"]; !held {
		t.Fatal("a bucket that was not full was forgotten")
	}
	allowed := 0
	for range 5 {
		if ok, _ := b.Reserve("drained", rl); ok {
			allowed++
		}
	}
	if allowed != 2 {
		t.Errorf("after two minutes away at one a minute the tenant was allowed %d requests, want 2", allowed)
	}
}

// What the registry holds follows the tenants of late, not every tenant it ever served.
// Mutation that turns this red: never sweep.
func TestIdleTenantsLeaveNoLimiterBehind(t *testing.T) {
	clock := &fakeClock{at: time.Unix(1_800_000_000, 0)}
	b := newBucketRegistry()
	b.now = clock.now
	rl := &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 60, Burst: 5}
	for i := range 1000 {
		b.Reserve(fmt.Sprintf("tenant-%04d", i), rl)
	}
	held := len(b.buckets)
	// One token each at one a second is back within a second, and the next sweep is due a minute after the last.
	clock.advance(idleSweepEvery)
	b.Reserve("still-here", rl)
	t.Logf("STATE | 1000 tenants, one request each | limiter entries held: %d | after %v idle and one more request: %d", held, idleSweepEvery, len(b.buckets))
	if held != 1000 || len(b.buckets) != 1 {
		t.Errorf("%d entries while busy and %d after the tenants went idle, want 1000 and 1", held, len(b.buckets))
	}
}

// The line budget forgets a tenant on the same rule: only once its budget is full again and no notice is owed.
// Mutations that turn this red: forget a budget that is not full, or forget one whose withheld lines are untold.
func TestTheLineBudgetForgetsOnlyFullBudgetsWithNothingUntold(t *testing.T) {
	clock := &fakeClock{at: time.Unix(1_800_000_000, 0)}
	b := &lineBudget{out: slog.New(slog.DiscardHandler), noticeEvery: time.Hour, byTenant: map[string]*tenantLines{}, now: clock.now}
	for i := range requestBurst {
		if !b.take("drained") {
			t.Fatalf("request %d of the burst had no room", i)
		}
	}
	if b.take("drained") {
		t.Fatal("the budget gave more than its burst")
	}
	for i := range 1000 {
		b.take(fmt.Sprintf("tenant-%04d", i))
	}
	// A tenant that was refused room has lines withheld, and the notice of them is still owed.
	for range requestBurst + 1 {
		b.take("owed")
	}
	b.withhold("owed", 3)
	b.byTenant["owed"].untold = 2
	held := len(b.byTenant)

	// Half a line a second: after a minute the drained tenant has thirty of fifty, and the thousand are full again.
	clock.advance(idleSweepEvery)
	b.take("still-here")
	if _, kept := b.byTenant["drained"]; !kept {
		t.Fatal("a budget that was not full was forgotten")
	}
	room := 0
	for range requestBurst {
		if b.take("drained") {
			room++
		}
	}
	if room != 30 {
		t.Errorf("after a minute away at half a line a second the tenant had room for %d requests, want 30", room)
	}
	// Long enough for every budget to be full: the one with lines untold stays, and nothing else does.
	clock.advance(10 * idleSweepEvery)
	b.take("still-here")
	if _, kept := b.byTenant["owed"]; !kept {
		t.Error("a tenant whose withheld lines were not yet told was forgotten")
	}
	t.Logf("STATE | 1002 tenants | line budget entries held: %d | after they went idle: %d", held, len(b.byTenant))
	if held != 1002 || len(b.byTenant) != 2 {
		t.Errorf("%d entries while busy and %d after, want 1002 and 2 (the one owed a notice and the one still here)", held, len(b.byTenant))
	}
}
