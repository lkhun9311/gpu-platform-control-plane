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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

const (
	identityNamespace = "default"
	identitySecret    = "gateway-api-keys"
	// identitySync bounds each wait for the cache to show a write.
	identitySync = 60 * time.Second
)

// identityEnv is a Server reading through the cache NewCache builds, over a real API server.
//
// The fake client is not used here on purpose.
// It serializes every object it returns, so its cost says nothing about the cache the gateway runs on.
type identityEnv struct {
	// direct writes past the cache, as the control API and the operator do.
	direct client.Client
	s      *Server
	// policies is how many bench policies exist, so a repeated setup creates only the difference.
	policies int
}

// startIdentityEnv starts an API server and the gateway's own cache on it.
//
// It fails without envtest's binaries, because a skipped measurement reads as one that was taken.
func startIdentityEnv(tb testing.TB) *identityEnv {
	tb.Helper()
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		assets = filepath.Join("..", "..", "bin", "k8s", "1.36.2-linux-amd64")
	}
	if _, err := os.Stat(filepath.Join(assets, "kube-apiserver")); err != nil {
		tb.Fatalf("no envtest binaries at %s (set KUBEBUILDER_ASSETS or run make setup-envtest): %v", assets, err)
	}
	env := &envtest.Environment{
		BinaryAssetsDirectory: assets,
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		tb.Fatalf("start envtest: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	tb.Cleanup(func() {
		cancel()
		_ = env.Stop()
	})

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		tb.Fatal(err)
	}
	if err := platformv1.AddToScheme(scheme); err != nil {
		tb.Fatal(err)
	}
	ca, cl, err := NewCache(ctx, cfg, scheme, identityNamespace, identitySecret)
	if err != nil {
		tb.Fatal(err)
	}
	go func() { _ = ca.Start(ctx) }()
	syncCtx, syncCancel := context.WithTimeout(ctx, identitySync)
	defer syncCancel()
	if !ca.WaitForCacheSync(syncCtx) {
		tb.Fatal("the cache never synced")
	}
	// The setup writes a thousand objects, which the default client rate would stretch to most of a minute.
	fast := rest.CopyConfig(cfg)
	fast.QPS, fast.Burst = 2000, 4000
	direct, err := client.New(fast, client.Options{Scheme: scheme})
	if err != nil {
		tb.Fatal(err)
	}
	return &identityEnv{
		direct: direct,
		s:      &Server{Client: cl, Namespace: identityNamespace, APIKeySecret: identitySecret},
	}
}

// benchKey is the i-th API key and benchTenant the tenant it belongs to.
func benchKey(i int) string    { return fmt.Sprintf("bench-key-%05d", i) }
func benchTenant(i int) string { return fmt.Sprintf("tenant-%04d", i) }

// setSecret replaces the key Secret's entries and returns once the cache shows the write.
func (e *identityEnv) setSecret(tb testing.TB, data map[string][]byte) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), identitySync)
	defer cancel()
	key := types.NamespacedName{Name: identitySecret, Namespace: identityNamespace}
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: identitySecret, Namespace: identityNamespace}, Data: data}
	var live corev1.Secret
	switch err := e.direct.Get(ctx, key, &live); {
	case apierrors.IsNotFound(err):
		if err := e.direct.Create(ctx, sec); err != nil {
			tb.Fatalf("create the key secret: %v", err)
		}
	case err != nil:
		tb.Fatalf("read the key secret: %v", err)
	default:
		sec.ResourceVersion = live.ResourceVersion
		if err := e.direct.Update(ctx, sec); err != nil {
			tb.Fatalf("update the key secret: %v", err)
		}
	}
	want := sec.ResourceVersion
	e.eventually(tb, "the cache shows the key secret write", func() bool {
		var got corev1.Secret
		return e.s.Client.Get(ctx, key, &got) == nil && got.ResourceVersion == want
	})
}

// setKeys stores n keys by their hash, the form the control API writes, spread over a thousand tenants.
func (e *identityEnv) setKeys(tb testing.TB, n int) {
	tb.Helper()
	data := make(map[string][]byte, n)
	for i := range n {
		data[HashedKeyEntry(benchKey(i))] = []byte(benchTenant(i % 1000))
	}
	e.setSecret(tb, data)
}

// benchPolicy is the i-th tenant's policy.
func benchPolicy(i int) *platformv1.GPUQuotaPolicy {
	return &platformv1.GPUQuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("bench-policy-%04d", i)},
		Spec: platformv1.GPUQuotaPolicySpec{
			Tenant:          benchTenant(i),
			TargetNamespace: fmt.Sprintf("ns-%04d", i),
			Limits:          platformv1.GPUQuotaLimits{GPUCount: 1},
			RateLimit:       &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 600, Burst: 10},
		},
	}
}

// setPolicies makes exactly n bench policies exist, one per tenant, and returns once the cache holds them.
func (e *identityEnv) setPolicies(tb testing.TB, n int) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), identitySync)
	defer cancel()
	lo, hi, create := e.policies, n, true
	if n < e.policies {
		lo, hi, create = n, e.policies, false
	}
	var wg sync.WaitGroup
	errs := make(chan error, hi-lo+1)
	// Sixteen writers keep a thousand creates to a few seconds without flooding the test API server.
	slots := make(chan struct{}, 16)
	for i := lo; i < hi; i++ {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if create {
				errs <- e.direct.Create(ctx, benchPolicy(i))
				return
			}
			errs <- e.direct.Delete(ctx, benchPolicy(i))
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			tb.Fatalf("write bench policies: %v", err)
		}
	}
	e.policies = n
	e.eventually(tb, fmt.Sprintf("the cache holds %d policies", n), func() bool {
		var list platformv1.GPUQuotaPolicyList
		return e.s.Client.List(ctx, &list) == nil && len(list.Items) == n
	})
}

// eventually polls until ok, and fails the test with what was awaited when it never becomes true.
func (e *identityEnv) eventually(tb testing.TB, what string, ok func() bool) {
	tb.Helper()
	deadline := time.Now().Add(identitySync)
	for !ok() {
		if time.Now().After(deadline) {
			tb.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// bearer is a request carrying key as its API key.
func bearer(key string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	return r
}

// BenchmarkResolveIdentity measures the two reads every authenticated request makes: its key to a tenant,
// and the tenant to its policy.
//
// The claim it supports is bytes and allocations per lookup against the number of keys and policies on the
// platform.
// Time per lookup is reported too, but this machine runs other jobs, so it is not the claim.
// It says nothing about fleet throughput: one process, one goroutine, no HTTP.
//
// Run: go test ./internal/gateway -run '^$' -bench BenchmarkResolveIdentity -benchmem -count=10
func BenchmarkResolveIdentity(b *testing.B) {
	e := startIdentityEnv(b)
	ctx := context.Background()

	e.setPolicies(b, 10)
	for _, keys := range []int{10, 1000, 7000} {
		e.setKeys(b, keys)
		// The last key, so a lookup that scanned would pay for every entry before it.
		r := bearer(benchKey(keys - 1))
		want := benchTenant((keys - 1) % 1000)
		b.Run(fmt.Sprintf("key/keys=%d", keys), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				tenant, ok, err := e.s.resolveTenant(ctx, r)
				if err != nil || !ok || tenant != want {
					b.Fatalf("got %q %v %v, want %q", tenant, ok, err, want)
				}
			}
		})
	}
	// A caller with no valid key makes the gateway do the same read.
	stranger := bearer("not-a-key")
	b.Run("unknown-key/keys=7000", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if tenant, ok, err := e.s.resolveTenant(ctx, stranger); err != nil || ok {
				b.Fatalf("got %q %v %v, want a refusal", tenant, ok, err)
			}
		}
	})

	e.setKeys(b, 10)
	for _, policies := range []int{10, 100, 1000} {
		e.setPolicies(b, policies)
		tenant := benchTenant(policies - 1)
		b.Run(fmt.Sprintf("policy/policies=%d", policies), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				p, err := e.s.policyForTenant(ctx, tenant)
				if err != nil || p.Spec.Tenant != tenant {
					b.Fatalf("got %v %v, want the policy of %q", p, err, tenant)
				}
			}
		})
	}

	e.setKeys(b, 7000)
	r := bearer(benchKey(6999))
	b.Run("both/keys=7000,policies=1000", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			tenant, ok, err := e.s.resolveTenant(ctx, r)
			if err != nil || !ok {
				b.Fatalf("got %q %v %v", tenant, ok, err)
			}
			if _, err := e.s.policyForTenant(ctx, tenant); err != nil {
				b.Fatal(err)
			}
		}
	})
}
