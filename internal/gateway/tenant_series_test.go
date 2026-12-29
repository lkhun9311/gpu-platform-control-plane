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
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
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
// many tenants has had one streamed answer from one model.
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
}
