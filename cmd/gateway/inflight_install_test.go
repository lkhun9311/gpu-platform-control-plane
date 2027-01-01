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

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// cappedAnswer installs the flags on a gateway whose tenant's policy caps its open requests, and returns what one request gets.
// The engine's address resolves to nothing, so an admitted request is answered 502.
func cappedAnswer(t *testing.T, rl rateLimitFlags, f inflightFlags) (int, string) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	s := &gateway.Server{Namespace: "gw", APIKeySecret: "keys", Client: fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&platformv1.InferenceDeployment{}, gateway.ModelNameIndex, func(o client.Object) []string {
			return []string{o.(*platformv1.InferenceDeployment).Spec.Model.Name}
		}).
		WithIndex(&platformv1.GPUQuotaPolicy{}, gateway.PolicyTenantIndex, gateway.PolicyTenantIndexer).
		WithObjects(
			&corev1.Secret{Namespace: "gw", Name: "keys", Data: map[string][]byte{"k": []byte("t")}},
			&platformv1.GPUQuotaPolicy{Name: "p",
				Spec: platformv1.GPUQuotaPolicySpec{Tenant: "t", TargetNamespace: "ns", MaxOpenRequests: 1}},
			&platformv1.InferenceDeployment{Namespace: "ns", Name: "d",
				Spec: platformv1.InferenceDeploymentSpec{Model: platformv1.InferenceModel{Name: "m"}, Port: 1}},
		).Build()}
	s.InitRateLimiter()
	closeStore, err := installInflightLimiter(s, rl, f)
	if err != nil {
		t.Fatalf("the gateway would not have started: %v", err)
	}
	t.Cleanup(func() { _ = closeStore() })
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
	r.Header.Set("Authorization", "Bearer k")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// failedAcquires is how often the in-flight store asked Redis for a slot and got no answer.
func failedAcquires(t *testing.T) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "gpuaas_gateway_inflight_redis_errors_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			if m.GetLabel()[0].GetValue() == "acquire" {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// A policy can cap a tenant while the gateway runs, so the store must be there although no flag asked for one.
// Mutation that turns this red: install nothing when the flag caps nobody.
func TestThePolicysCapHasAStoreWithoutTheFlag(t *testing.T) {
	if code, body := cappedAnswer(t, rateLimitFlags{store: rateLimitStoreMemory}, inflightFlags{}); code != http.StatusBadGateway {
		t.Fatalf("a tenant under its policy's cap got %d %s, want the 502 of the engine that is not there", code, body)
	}
}

// These flags started a gateway before policies had a cap, so they still must, and the cap they cannot hold refuses.
// Mutations that turn this red: return the store's error when no flag caps a tenant, or drop it when one does.
func TestAStoreThatCannotCountStopsOnlyWhoAskedForIt(t *testing.T) {
	moved := redisFlags()
	moved.redis.KeyPrefix = "team-a:ratelimit:"
	moved.redis.FailurePolicy = gateway.RedisFailureClosed
	short := redisFlags()
	short.redis.FailurePolicy = gateway.RedisFailureClosed
	def := inflightFlags{leaseTTL: gateway.DefaultInflightLeaseTTL, keyPrefix: gateway.DefaultInflightKeyPrefix}
	for name, c := range map[string]struct {
		rl rateLimitFlags
		f  inflightFlags
	}{
		"the in-flight keys would be shared": {moved, def},
		"the lease is too short to renew":    {short, inflightFlags{leaseTTL: time.Millisecond, keyPrefix: def.keyPrefix}},
	} {
		if code, body := cappedAnswer(t, c.rl, c.f); code != http.StatusServiceUnavailable || !strings.Contains(body, "inflight_unavailable") {
			t.Errorf("%s: the capped tenant got %d %s, want 503 inflight_unavailable", name, code, body)
		}
		c.f.caps = "*=5"
		if _, err := installInflightLimiter(&gateway.Server{}, c.rl, c.f); err == nil {
			t.Errorf("%s: a gateway whose flag caps every tenant would have started", name)
		}
	}
}

// The flag's cap still needs the closed failure policy, and a policy's cap does not, because its field says an outage refuses.
// Mutations that turn this red: ask for the closed policy whatever the flag says, or never.
func TestOnlyTheFlagsCapNeedsTheClosedFailurePolicy(t *testing.T) {
	local := redisFlags()
	f := inflightFlags{leaseTTL: gateway.DefaultInflightLeaseTTL, keyPrefix: gateway.DefaultInflightKeyPrefix}
	// Redis does not answer, so the store refuses, and only its own error count tells that from a gateway with no store.
	before := failedAcquires(t)
	if code, body := cappedAnswer(t, local, f); code != http.StatusServiceUnavailable || !strings.Contains(body, "inflight_unavailable") {
		t.Errorf("the capped tenant got %d %s while Redis was down, want 503 inflight_unavailable", code, body)
	}
	if failedAcquires(t) == before {
		t.Error("Redis was never asked, so the local failure policy left the gateway without a store")
	}
	f.caps = "*=5"
	if _, err := installInflightLimiter(&gateway.Server{}, local, f); err == nil {
		t.Error("the flag's cap started beside the local failure policy, which the in-flight store does not have")
	}
}
