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

// Package gateway implements the tenant-aware OpenAI-compatible serving gateway.
package gateway

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ModelNameIndex is the cache field-index key over InferenceDeployment.spec.model.name.
//
// Routing resolves a requested model to its Service via this index, with no CR field selector and no per-request apiserver call.
const ModelNameIndex = ".spec.model.name"

// Server holds the gateway's shared dependencies and HTTP handlers.
type Server struct {
	// replica bounds the completion requests this process holds at once (replicabound.go).
	replica replicaBound
	// Client reads InferenceDeployment, GPUQuotaPolicy, and the api-keys Secret from the scoped cache.
	Client client.Client
	// reportBackendState makes a response carry the pressure reading its admission decision was made from.
	//
	// The benchmark needs it: "not_engaged" at a cache usage of 0.10 and at 0.83 against a 0.85 threshold are
	// the same string and opposite conclusions.
	// Nobody else does, so it defaults off.
	reportBackendState bool
	// enforceBenchmarkProfile refuses a request body outside the M5-b experiment's registered text-only shape.
	//
	// Off by default, and that default is the point: this gateway is not only the experiment's.
	// A caller sending tool definitions is making a legitimate request, and a profile that refused it everywhere
	// would be the experiment imposing its scope on traffic it has no authority over.
	// A benchmark run turns it on; nobody else does.
	enforceBenchmarkProfile bool
	// bindPriority writes the tenant tier's engine priority into every forwarded request.
	//
	// Off by default because it only means anything to an engine started with priority scheduling, and an
	// experiment that did not register it must not have its traffic reordered under it.
	bindPriority bool
	// recorder writes the per-request record the measurement pilot reads; nil, the default, records nothing.
	recorder *RequestRecorder
	// diagnostics keeps the last finished requests for their own tenant to read back; nil, the default, keeps nothing.
	diagnostics *diagnosticsRing
	// requestLines takes the three lines per request LogRequests turns on; nil, the default, writes none.
	requestLines *numberedLines
	// lineBudget bounds the ones of requests that ask no backend; it is set together with requestLines.
	lineBudget *lineBudget
	// metricsTokenDigest is the SHA-256 of the bearer token /metrics demands, or nil for no authentication.
	//
	// Nil is the default so an existing deployment that sets no flag keeps scraping exactly as before.
	metricsTokenDigest []byte
	// usageTokenDigest is the SHA-256 of the bearer token /usage demands; nil falls back to metricsTokenDigest.
	usageTokenDigest []byte
	// Namespace and APIKeySecret locate the api-keys Secret used to resolve tenants.
	Namespace    string
	APIKeySecret string
	// ready flips true once the cache has synced, gating readiness.
	ready atomic.Bool
	// buckets holds the per-tenant token buckets, populated by cmd/gateway/main.go at assembly.
	//
	// Design rationale (design spec Components section): rate limiting only means anything if the remaining-token state survives across requests.
	//
	// A bucket built per request would always look full and never limit anything.
	//
	// So one process-wide registry holds them all.
	buckets *bucketRegistry
	// limiter, when set, decides in place of buckets; it is the shared store InitSharedRateLimiter installs.
	limiter RateLimiter
	// tokens keeps the token budgets on the same store as the request buckets; while it is nil a tenant with a token rate is refused.
	tokens TokenLimiter
	// sharedStore is true when the rate limit is shared through Redis, which is the declaration that more than one replica may run.
	// It is what makes the gateway refuse the per-process features those replicas would each apply on their own.
	sharedStore bool
	// inflight counts the open requests of every tenant that has a cap; while it is nil a capped tenant is refused.
	inflight InflightLimiter
	// pickers asks the endpoint pickers of delegated deployments, and picked is the transport to the engines they name.
	pickers    endpointPickers
	pickerLook pickerLooks
	picked     http.RoundTripper
	pickedOnce sync.Once
	// LiveSlices reads EndpointSlices from the apiserver and not from the cache, for the served revision check alone.
	// Without it that check is refused, because the cache leaves out the slices the operator's labels are not on.
	LiveSlices client.Reader
	// served bounds how many served revision checks run at once.
	served servedRuns
	// resends is the budget for sending unanswered requests again; nil, the default, sends none.
	resends *resendBudgets
	// inflightLimits is the cap per tenant from the flag; openCap joins it with the policy's.
	inflightLimits InflightLimits
	// mode records which admission-control mode admitter implements, purely for the mode label on the admission metrics.
	//
	// It travels alongside admitter rather than being derived from it, since the two are set together by SetAdmitter and a type switch on admitter would need one arm per implementation anyway.
	//
	// The zero value "" is treated as AdmissionOff at the call site, matching admitter's nil default below.
	mode AdmissionMode
	// admitter runs the admission-control stage in chatCompletions, between backend resolution and the proxy handoff.
	//
	// nil (always so unless SetAdmitter is called) makes chatCompletions default to an offAdmitter, so a gateway that never configures admission control keeps its pre-admission-guard behavior exactly.
	admitter Admitter
	// usage is the per-tenant usage ledger; nil records nothing.
	usage *UsageLedger
	// backendOverride swaps out model-to-backend resolution in tests.
	//
	// nil (always so in production) makes resolveBackend use the real backendFor.
	//
	// Why the hook exists (plan Task 6).
	//
	// backendFor builds an in-cluster DNS address of the form http://<name>.<ns>.svc:<port>.
	//
	// No test process can reach that address.
	//
	// Overriding just the resolved address lets the whole pipeline run for real against an httptest server.
	//
	// The production path runs unchanged whenever the hook is nil.
	//
	// So this never bypasses production behavior.
	//
	// The hook returns a bare *url.URL rather than a *BackendRef, since tests only need the pipeline to reach an httptest server; resolveBackend wraps it into a BackendRef carrying just URL and Model.
	backendOverride func(model string) *url.URL
	// backendsOverride is backendOverride for a model with several candidates, so the fallback path can run
	// through the whole pipeline in a test; nil in production, and it wins over backendOverride when set.
	backendsOverride func(model string) []*url.URL
	// refsOverride is backendsOverride with whole BackendRefs, so a test can give a backend an admission mode; nil in production, and it wins over both.
	refsOverride func(model string) []*BackendRef
	// holdCap admits every HoldCap backend, built on first use so a gateway with none never makes one.
	holdCap     holdCapAdmitter
	holdCapOnce sync.Once
	// holdBudget is charged by every admitter that holds a request, built on first use with DefaultHoldLimits.
	holdBudget     *holdBudget
	holdBudgetOnce sync.Once
	// responseHeaderTimeout bounds the wait for upstream response headers.
	//
	// Zero selects proxy.go's defaultResponseHeaderTimeout (30s), so production leaves it unset.
	//
	// Why a field rather than a constant.
	//
	// This value directly sets how long a 504 takes to surface.
	//
	// Pinned at 30s, any spec covering the 504 mapping would have to wait 30s, so no such spec gets written and the branch goes unverified.
	//
	// An unverified 504 branch is the dangerous kind, since deleting it degrades silently to 502 rather than failing.
	//
	// A field lets tests drive the same code path with a short bound.
	responseHeaderTimeout time.Duration
	// bodyIdleTimeout bounds the silence between an upstream's response headers and its next body byte, and between body bytes.
	//
	// Zero selects defaultBodyIdleTimeout, so production leaves it unset; tests shorten it.
	bodyIdleTimeout time.Duration
	// transport is the single outbound Transport every proxied request reuses, and transportOnce builds it on first use.
	//
	// The connection pool lives inside the Transport, so it is only a pool at all while one Transport outlives many requests.
	//
	// Construction is deferred rather than done at assembly because responseHeaderTimeout is set on the struct after it is built (production leaves it zero, tests shorten it), and a Transport built too early would capture the wrong bound.
	transport     *http.Transport
	transportOnce sync.Once
	// retiring sends over transport and leaves connections behind once an engine has left; nil unless RetireLeftEndpoints was called.
	retiring *retiringTransport
	// unpooledPlain is transport without reuse, for a backend with several engines, and unpooledOnce derives it on first use.
	unpooledPlain *http.Transport
	unpooledOnce  sync.Once
	// engineTLS reaches the engines that require mutual TLS; nil refuses every request to one.
	// engineTLSUnpooled is the same without reuse, and UseEngineTLS sets both, so neither can be there without the other.
	engineTLS, engineTLSUnpooled *enginetls.Transport
	// routingConfig sizes the routing policies' state, and router is built from it on first use, so a gateway whose
	// backends name no policy never builds one.
	routingConfig RoutingConfig
	router        *router
	routerOnce    sync.Once
	// TracerProvider is where the gateway's spans go; nil means the global provider, which is a no-op unless tracing.Setup installed an exporter.
	TracerProvider trace.TracerProvider
	// TrustClientTraceContext makes a caller's traceparent the parent of the request span.
	// Off by default, because the header arrives before authentication: an untrusted caller's request starts a new trace linked to its own (review of #741).
	TrustClientTraceContext bool
}

// SetRoutingConfig replaces the registered routing sizes; it must be called before the first request.
func (s *Server) SetRoutingConfig(c RoutingConfig) error {
	if err := c.Validate(); err != nil {
		return err
	}
	s.routingConfig = c
	return nil
}

// routerFor returns the process-wide router, built the first time a policy needs it.
func (s *Server) routerFor() *router {
	s.routerOnce.Do(func() {
		cfg := s.routingConfig
		if cfg == (RoutingConfig{}) {
			cfg = DefaultRoutingConfig()
		}
		s.router = newRouter(cfg)
	})
	return s.router
}

// sharedTransport returns the process-wide outbound Transport, building it the first time it is asked for.
//
// sync.Once rather than a plain nil check because chatCompletions runs concurrently, and two requests racing to build a Transport would leave one of them with a pool nobody else uses.
func (s *Server) sharedTransport() http.RoundTripper {
	pooled := engineRoundTripper{plain: s.plainTransport(), encrypted: s.engineTLS}
	// Read after plainTransport, whose Once is what orders this with RetireLeftEndpoints.
	if s.retiring != nil {
		pooled.plain = s.retiring
	}
	return pooled
}

// plainTransport is the one pool of connections to engines that do not require mutual TLS.
func (s *Server) plainTransport() *http.Transport {
	s.transportOnce.Do(func() {
		s.transport = newTransport(s.responseHeaderTimeout)
	})
	return s.transport
}

// unpooledTransport is the shared transport's twin that opens a connection for each request and keeps none.
//
// Both of its halves are cloned from the shared one's and not built beside them, so a timeout, a proxy or a certificate cannot differ between the two.
// Each has a pool of its own that stays empty, so it can neither find an idle connection nor leave one behind.
func (s *Server) unpooledTransport() http.RoundTripper {
	s.unpooledOnce.Do(func() {
		t := s.plainTransport().Clone()
		t.DisableKeepAlives = true
		s.unpooledPlain = t
	})
	return engineRoundTripper{plain: s.unpooledPlain, encrypted: s.engineTLSUnpooled}
}

// markReady marks the gateway ready to serve.
func (s *Server) markReady() { s.ready.Store(true) }

// MarkReady is the exported entry point for the binary to flip readiness after the cache's first sync.
func (s *Server) MarkReady() { s.markReady() }

// InitRateLimiter installs the per-tenant token bucket registry, and the token budgets beside it.
//
// Why this method exists.
//
// Both the buckets field and bucketRegistry are unexported, so cmd/gateway/main.go cannot populate them via a struct literal.
//
// Keeping the type unexported means the bucket internals can change without touching the assembly code.
func (s *Server) InitRateLimiter() {
	s.buckets = newBucketRegistry()
	s.tokens = newTokenBudgets()
}

// InitSharedRateLimiter installs the Redis store every replica shares, and returns the function that closes its pool.
// It does not contact Redis, so a gateway starting during an outage serves by the failure policy rather than not at all.
func (s *Server) InitSharedRateLimiter(cfg RedisRateLimitConfig) (func() error, error) {
	l, err := newRedisLimiter(cfg)
	if err != nil {
		return nil, err
	}
	s.useSharedLimiter(l)
	s.tokens = l
	return l.Close, nil
}

// useSharedLimiter is InitSharedRateLimiter with the limiter already built, so a test can install a fake one.
func (s *Server) useSharedLimiter(l RateLimiter) {
	s.limiter = l
	s.sharedStore = true
}

// InitInflightLimiter installs the store that counts open requests, on the store the rate limit uses, and the flag's caps.
// It is installed when the flag caps nobody too, because a policy can cap a tenant at any time.
// The memory store counts in this process; the Redis store is shared, and returns the function that closes its pool.
// The Redis store has no local fallback, so it is fail-closed whatever the rate limit's failure policy is.
func (s *Server) InitInflightLimiter(limits InflightLimits, shared *RedisInflightConfig) (func() error, error) {
	s.inflightLimits = limits
	if shared == nil {
		s.inflight = newMemoryInflight()
		return func() error { return nil }, nil
	}
	r, err := newRedisInflight(*shared)
	if err != nil {
		return nil, err
	}
	// A Redis configured so the recovery hold could miss lost data stops the gateway, because its cap would not hold.
	warning, err := r.CheckServer(context.Background())
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	if warning != "" {
		log.Log.WithName("inflight").Error(errors.New(warning), "the Redis in-flight store's configuration is unchecked")
	}
	s.inflight = r
	return r.Close, nil
}

// errNoInflightStore is why a capped tenant is refused by a gateway that logged at start that it could not build the store.
var errNoInflightStore = errors.New("this gateway has no store to count open requests on")

// acquireInflight takes the tenant's in-flight reservation, or answers the refusal and returns false.
// A full cap is 429, because the tenant is over its own budget.
// A store that cannot decide is 503, for the same reason as an undecided rate limit: nobody measured the tenant.
// So is a gateway that has no store: it starts without one when only a policy could need it, and then must not serve that policy's tenant uncounted.
func (s *Server) acquireInflight(ctx context.Context, w http.ResponseWriter, tenant, model string, limit int) (InflightLease, bool) {
	if limit <= 0 {
		return noLease{}, true
	}
	var (
		lease   InflightLease
		outcome inflightOutcome
		wait    time.Duration
		err     = errNoInflightStore
	)
	if s.inflight != nil {
		lease, outcome, wait, err = s.inflight.Acquire(ctx, tenant, limit)
	}
	switch {
	case err != nil:
		inflightDecisions.WithLabelValues(tenant, "unavailable").Inc()
		log.FromContext(ctx).Error(err, "in-flight cap could not be decided; refusing")
		w.Header().Set("Retry-After", "1")
		requests.WithLabelValues(tenant, model, strconv.Itoa(http.StatusServiceUnavailable)).Inc()
		writeJSONErrorCode(w, http.StatusServiceUnavailable, "inflight_unavailable",
			"the shared in-flight store is unavailable and this gateway refuses rather than serving uncounted")
		return nil, false
	case outcome == inflightRecovering:
		inflightDecisions.WithLabelValues(tenant, "recovering").Inc()
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(wait)))
		requests.WithLabelValues(tenant, model, strconv.Itoa(http.StatusServiceUnavailable)).Inc()
		writeJSONErrorCode(w, http.StatusServiceUnavailable, "inflight_recovering",
			"the shared in-flight store lost its reservations and refuses until every live one has been re-asserted")
		return nil, false
	case outcome == inflightFull:
		inflightDecisions.WithLabelValues(tenant, "full").Inc()
		requests.WithLabelValues(tenant, model, strconv.Itoa(http.StatusTooManyRequests)).Inc()
		writeJSONErrorCode(w, http.StatusTooManyRequests, "inflight_limited",
			"the tenant already has its in-flight cap of requests being served")
		return nil, false
	}
	inflightDecisions.WithLabelValues(tenant, "admitted").Inc()
	return lease, true
}

// watchLeaseLoss ends the attempt when its reservation can no longer be shown held, as the idle bound does.
// The slot may already be another request's, so serving on would put the tenant over its cap.
// The flag records that the loss is what ended the attempt, and stop ends the watch when the request does.
func watchLeaseLoss(lease InflightLease, cancelAttempt context.CancelFunc) (lost *atomic.Bool, stop func()) {
	lost = new(atomic.Bool)
	ch := lease.Lost()
	if ch == nil {
		return lost, func() {}
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			lost.Store(true)
			cancelAttempt()
		case <-done:
		}
	}()
	return lost, func() { close(done) }
}

// rateLimiter is the installed store, or nil when none was.
// It returns a nil interface rather than one holding a nil *bucketRegistry, so the caller's nil check means what it says.
func (s *Server) rateLimiter() RateLimiter {
	if s.limiter != nil {
		return s.limiter
	}
	if s.buckets != nil {
		return s.buckets
	}
	return nil
}

// CheckSharedStoreAdmission refuses every process-wide admission mode but off under the shared store.
//
// static-cap and prospective keep per-backend budgets, which N replicas would multiply by N.
// serial-prefill and fixed-spacing keep per-backend turn order, which N replicas would run N at a time.
// kv-aware keeps its engage and release hysteresis per process, and its not-reporting alert joins with unless on(),
// so one replica's telemetry would hide another's silence; it has not been shown correct at more than one replica.
// So the supported multi-replica profile is exactly the shared store with admission off, and nothing else is claimed.
// The shared store is the only reason to run more than one replica, so it is where this is checked.
func CheckSharedStoreAdmission(mode AdmissionMode) error {
	if mode == AdmissionOff {
		return nil
	}
	return fmt.Errorf("--admission-mode=%s keeps its state in one gateway process, so it cannot run with the shared "+
		"rate limit store, which exists to run more than one; use off, or the memory store at one replica", mode)
}

// Feature labels for a request refused because the shared store met a per-process feature.
const (
	singleGatewayHoldCap        = "holdcap"
	singleGatewayPrefixAffinity = "prefix_affinity"
	singleGatewayPendingPrefill = "pending_prefill"
)

// singleGatewayFeature names the per-process feature a request would use, when the shared store means other replicas
// may be applying their own copy of it, or returns empty.
//
// HoldCap counts only as the head, because holdCapTargets drops a HoldCap backend from the tail and nothing reaches it there.
// PrefixAffinity and PendingPrefill count when routingPolicyFor selects them, the same rule routing applies.
// They do not count while a release routes by weight, because the weights are asked first.
// RoundRobin and LeastQueue keep per-replica counters too, but only spread load, and promise nothing N replicas break.
func (s *Server) singleGatewayFeature(targets []*BackendRef) string {
	if !s.sharedStore || len(targets) == 0 {
		return ""
	}
	if targets[0].Admission == AdmissionHoldCap {
		return singleGatewayHoldCap
	}
	// While a release's weights choose the head, no request consults the policy's index.
	if heads, _ := weightedHeads(targets); len(heads) > 0 {
		return ""
	}
	switch routingPolicyFor(targets) {
	case platformv1.RoutingPolicyPrefixAffinity:
		return singleGatewayPrefixAffinity
	case platformv1.RoutingPolicyPendingPrefill:
		return singleGatewayPendingPrefill
	}
	return ""
}

// SetAdmitter installs the admission-control implementation and the mode label it reports on metrics.
//
// Why this method exists (mirrors InitRateLimiter above): admitter is unexported, so cmd/gateway/main.go cannot populate it via a struct literal.
//
// mode travels through the same call so the two can never drift out of step with each other.
// ReportBackendState turns the X-Backend-State header on or off.
//
// Off by default and turned on only by the benchmark: a deployment serving real tenants has no reason to
// tell a caller how full its KV cache is.
func (s *Server) ReportBackendState(on bool) { s.reportBackendState = on }

// EnforceBenchmarkProfile turns the M5-b request-profile check on.
//
// Separate from the admission mode because it is not an admission decision: a body outside the profile is
// refused before the guard is consulted, and internal/bench/report.go reads that refusal as pre-admission so it
// never enters either term of the admitted-work fraction.
func (s *Server) EnforceBenchmarkProfile(on bool) { s.enforceBenchmarkProfile = on }

// BindPriority turns on binding the engine's priority to the tenant's tier (see bindEnginePriority).
func (s *Server) BindPriority(on bool) { s.bindPriority = on }

// RecordRequests makes the gateway write its per-request record to r; nil turns it off.
func (s *Server) RecordRequests(r *RequestRecorder) { s.recorder = r }

func (s *Server) SetAdmitter(mode AdmissionMode, a Admitter) {
	s.mode = mode
	s.admitter = a
	if h, ok := a.(holdBudgetUser); ok {
		h.useHoldBudget(s.holds())
	}

	// Publish the mode here rather than in main, for the same reason mode travels through this call at
	// all: this is the one place that knows which Admitter is actually installed, so the series cannot
	// claim a mode the gateway is not running.
	admissionModeActive.Reset()
	admissionModeActive.WithLabelValues(string(mode)).Set(1)
}

// readyz returns 200 only once the cache has synced, else 503 so the Pod stays out of Service endpoints.
func (s *Server) readyz(w http.ResponseWriter, _ *http.Request) {
	if !s.ready.Load() {
		http.Error(w, "cache not synced", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// fail ends the request with the given status code and records it.
//
// Why route this through one helper.
//
// Every failure branch must both write a code and count it.
//
// Routing them all through one helper is what keeps a branch from silently going unobserved.
//
// model may be empty: the auth, policy, and rate-limit stages run before the body is parsed, so no model is known yet.
//
// The empty label records exactly that.
//
// The response body is the OpenAI-style JSON envelope from writeJSONError, not plaintext, so every gateway failure looks the same to a client regardless of which pipeline stage produced it.
// HeaderAdmissionTier and HeaderAdmissionReason carry the gateway's own admission decision to the caller.
//
// They exist for the benchmark's evidence files, which recorded a status and nothing else: the tier the
// gateway resolved and the reason it refused both had to be reconstructed afterwards from configuration that
// the evidence did not contain.
// A header costs a few bytes on a response the caller is already receiving.
const (
	HeaderAdmissionTier   = "X-Admission-Tier"
	HeaderAdmissionReason = "X-Admission-Reason"
	// HeaderBackendState carries the pressure reading a pressure-driven admission control decided on.
	//
	// Off by default: backend occupancy is not a caller's business.
	// The benchmark turns it on because the question it exists to answer -- whether the guard saw the
	// pressure and let it through, or never saw pressure at all -- cannot be read from the decision
	// alone.
	HeaderBackendState = "X-Backend-State"
)

// formatBackendState renders a snapshot compactly enough to sit in a header and parse without ambiguity.
func formatBackendState(st BackendState) string {
	return fmt.Sprintf("kv=%.3f,waiting=%d,engaged=%d,fresh=%d",
		st.CacheUsage, st.Waiting, boolToDigit(st.Engaged), boolToDigit(st.Fresh))
}

func boolToDigit(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Server) fail(w http.ResponseWriter, tenant, model string, code int) {
	requests.WithLabelValues(tenant, model, strconv.Itoa(code)).Inc()
	writeJSONError(w, code, http.StatusText(code))
}

// unresolvedModelLabel is the fixed model label recorded when the requested model never resolved to a backend.
//
// Why a sentinel and not the requested name (design spec Observability section, "Unbounded-cardinality values ... are never labels").
//
// On the 404 and 502 routing paths the model is an arbitrary string lifted straight out of the request body, so an authenticated tenant looping over random names mints one new time series per name in requests_total.
//
// A counter's series are never reclaimed, so that walks the gateway's /metrics response and the scraping Prometheus into the ground, and it takes an authenticated client rather than an attacker to do it by accident.
//
// Every other model label in this file is bounded: the pre-routing stages pass an empty string, and the post-routing stages only run once resolveBackend has matched a configured InferenceDeployment.
//
// The leading underscore keeps the sentinel from ever colliding with a real model name, which must be a valid CR field value.
const unresolvedModelLabel = "_unresolved"

// failUnresolvedModel ends a request whose model never resolved to a backend, recording it under the sentinel label rather than the requested name.
//
// The requested name is not lost, only kept out of the label set: it goes into the caller's error body here and into the log line at each call site, both of which cost nothing per distinct value.
func (s *Server) failUnresolvedModel(w http.ResponseWriter, tenant, model string, code int) {
	requests.WithLabelValues(tenant, unresolvedModelLabel, strconv.Itoa(code)).Inc()
	// %q rather than %s so an empty or whitespace-only name is still visible to whoever has to debug it.
	writeJSONError(w, code, fmt.Sprintf("%s: model %q", http.StatusText(code), model))
}

// failReason ends the request with status and an explicit machine-readable reason, then records it.
//
// Why this cannot just be fail(): the admission guard's reasons ("input_rate_limit" here, "kv_cache_pressure" in Task 3) are not derivable from the HTTP status the way fail()'s errorCode mapping assumes, since both share status 429.
//
// Retry-After is set to 5s (design spec Config and API section) because an admission-guard 429 is expected to clear once bucket capacity or backend pressure recovers, at a time the gateway cannot compute.
// The RPM limiter's 429 can compute it, and carries retryAfterSeconds instead. refuseAdmission answers a request admission refused, with the status its reason calls for.
func (s *Server) refuseAdmission(w http.ResponseWriter, tenant, model, reason string) {
	switch {
	// A request larger than the bucket can ever hold is refused permanently, so it must not carry the retry hint
	// failReason attaches: a client obeying it would retry an arithmetically impossible request forever. 413
	// rather than 429 for the same reason — the caller's action is a smaller prompt, not a later one.
	// The 413 does not go through failReason, so before the X-Admission-Reason header existed its reason reached
	// nowhere a client could record it.
	// That is why the 1,788 refusals in the 2026-09-03 run had to be explained months later by reading the
	// runner's flags and the gateway's defaults.
	case reason == reasonInputExceedsBurst || reason == reasonInputExceedsReservation:
		s.fail(w, tenant, model, http.StatusRequestEntityTooLarge)
	// The gateway running out of room to hold is not the policy deciding, so it is not 429: internal/bench reads every 429
	// as the guard shedding work, and a 429 tells the caller it exceeded a rate it may never have reached.
	case refusedForHold(reason):
		s.failReason(w, tenant, model, http.StatusServiceUnavailable, reason)
	default:
		s.failReason(w, tenant, model, http.StatusTooManyRequests, reason)
	}
}

func (s *Server) failReason(w http.ResponseWriter, tenant, model string, code int, reason string) {
	requests.WithLabelValues(tenant, model, strconv.Itoa(code)).Inc()
	w.Header().Set("Retry-After", "5")
	writeJSONErrorCode(w, code, reason, http.StatusText(code))
}

// settlePriority binds the tier's engine priority into the request when it should be bound, and otherwise removes a
// caller's own priority from a request that may still reach an engine scheduling by it.
func (s *Server) settlePriority(w http.ResponseWriter, r *http.Request, tr *requestTrace, meta RequestMeta, tier string,
	holdCap bool, reachable []*BackendRef) error {
	if s.bindsPriority(holdCap, reachable) {
		p, err := bindEnginePriority(r, tier)
		if err != nil {
			return err
		}
		w.Header().Set(HeaderEnginePriority, strconv.Itoa(p))
		tr.priority(p)
		return nil
	}
	if meta.CallerPriority && anyPriorityScheduled(reachable) {
		return stripEnginePriority(r)
	}
	return nil
}

// codeRateLimitUnavailable refuses a request whose tenant's rate could not be read from the store.
const codeRateLimitUnavailable = "rate_limit_unavailable"

// takeRateToken takes a token from the tenant's bucket, or answers the refusal and returns false.
// It is a step of chatCompletions kept in its own function so the handler stays under the complexity bound.
//
// An unfinished Server is answered 503, not 429.
// Both are refusals, but 429 tells the caller they exceeded a budget that in this state was never being applied,
// and the retry it invites will be refused the same way forever.
func (s *Server) takeRateToken(ctx context.Context, rs *requestSpan, w http.ResponseWriter, tenant string,
	policy *platformv1.GPUQuotaPolicy) bool {
	limiter := s.rateLimiter()
	if limiter == nil {
		log.FromContext(ctx).Error(nil, "rate limiter was never initialised; refusing rather than serving unlimited")
		s.fail(w, tenant, "", http.StatusServiceUnavailable)
		return false
	}
	st := rs.stage(stageRateLimit)
	// The limiter annotates this span itself with which store decided and, for Redis, the breaker's state.
	ok, wait, err := limiter.Decide(st.ctx, tenant, policy.Spec.RateLimit)
	st.span.SetAttributes(attribute.Bool("ratelimit.allowed", ok))
	st.endWith(err)
	if err != nil {
		// 503, not 429, for the same reason as an uninstalled limiter: nobody measured this tenant over its budget.
		// Retry-After is a second, the breaker's cooldown, after which the replica asks Redis again.
		log.FromContext(ctx).Error(err, "rate limit could not be decided; refusing")
		w.Header().Set("Retry-After", "1")
		requests.WithLabelValues(tenant, "", strconv.Itoa(http.StatusServiceUnavailable)).Inc()
		writeJSONErrorCode(w, http.StatusServiceUnavailable, codeRateLimitUnavailable,
			"the shared rate limit store is unavailable and this gateway refuses rather than serving unmetered")
		return false
	}
	if !ok {
		// Counted separately from requests{code="429"}; the two answer different questions.
		rateLimited.WithLabelValues(tenant).Inc()
		if wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(wait)))
		}
		s.fail(w, tenant, "", http.StatusTooManyRequests)
		return false
	}
	rateAdmitted.WithLabelValues(tenant).Inc()
	return true
}

// bodyIdleBound is the configured idle bound, or the default when none was set.
func (s *Server) bodyIdleBound() time.Duration {
	if s.bodyIdleTimeout > 0 {
		return s.bodyIdleTimeout
	}
	return defaultBodyIdleTimeout
}

// retryAfterSeconds is the Retry-After for a tenant whose next token is wait away.
//
// Rounded up, because the header counts whole seconds and a client retrying on the floor arrives before the token.
// Up to one second is added at random, because clients refused in the same instant are told the same second and
// would otherwise return together and be refused together.
func retryAfterSeconds(wait time.Duration) int {
	return int(math.Ceil(wait.Seconds())) + rand.IntN(2) //nolint:gosec // spreads retries; nothing depends on it being unpredictable
}

// resolveBackend resolves a model to its backend.
//
// It prefers the test hook over the real backendFor.
func (s *Server) resolveBackend(ctx context.Context, policy *platformv1.GPUQuotaPolicy, model string) ([]*BackendRef, error) {
	if s.refsOverride != nil {
		return s.refsOverride(model), nil
	}
	if s.backendsOverride != nil {
		urls := s.backendsOverride(model)
		refs := make([]*BackendRef, 0, len(urls))
		for _, u := range urls {
			refs = append(refs, &BackendRef{URL: u, Model: model})
		}
		return refs, nil
	}
	if s.backendOverride != nil {
		// The hook only fabricates a URL; Namespace/Name/Port stay zero-valued, since tests using it only need the pipeline to reach an httptest server, not a real backend's identity.
		return []*BackendRef{{URL: s.backendOverride(model), Model: model}}, nil
	}
	return s.backendsFor(ctx, policy, model)
}

// requestMetaStatus is the status a request whose body readRequestMeta refused is answered with.
func requestMetaStatus(err error) int {
	// A shape refusal is answered 422 rather than 400, because the body parsed: telling the caller their
	// JSON is malformed sends them after a syntax bug that is not there. internal/bench/report.go reads
	// this status as a pre-admission refusal, so a profile violation is never counted as work the guard shed.
	if errors.Is(err, ErrProfileViolation) {
		return http.StatusUnprocessableEntity
	}
	// A body over the cap is not malformed, and 400 told the caller to fix their JSON when the JSON was
	// fine.
	// MaxBytesReader reports the case as a distinguishable type precisely so it can be separated.
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return http.StatusRequestEntityTooLarge
	}
	// A body still arriving at the server's read deadline is not malformed either; it never finished.
	// 400 would send the caller after a syntax bug, where the fix is to send the body faster or smaller.
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return http.StatusRequestTimeout
	}
	return http.StatusBadRequest
}

// countedInLog lets the request log wait for a request, and refuses one that comes after the log has ended.
//
// It is outside the handler because the log can end as long as nobody has said that this request may write to it.
func (s *Server) countedInLog(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.requestLines != nil {
			if !s.requestLines.enter() {
				w.Header().Set("Connection", "close")
				http.Error(w, "the gateway is shutting down", http.StatusServiceUnavailable)
				return
			}
			defer s.requestLines.leave()
		}
		next(w, r)
	}
}

// chatCompletions serves the OpenAI-compatible chat completions pipeline.
//
// The ordering is the point (design spec Request flow section).
//
//  1. request id: every log line and the upstream call share one id, or tracing breaks.
//  2. auth: an unidentified request stops here (401).
//  3. policy: identified but unauthorized stops here (403).
//  4. rate limit: over its share stops here (429).
//  5. body parse: extract the model (400).
//  6. routing: resolve the model to a backend (404).
//  7. admission: the process-wide mode (off, static-cap, kv-aware, prospective, serial-prefill or
//     fixed-spacing), or HoldCap where the backend's status reports it in force, decides whether the request
//     proceeds, waits or is refused (429; 400 for a shape HoldCap refuses).
//  8. proxy: hand off upstream (502/504, or whatever the upstream returns).
//
// Why auth precedes rate limiting.
//
// The limiter keys on tenant and cannot judge without one.
//
// Limiting anonymous traffic would also let an attacker drain someone else's bucket and stall that tenant.
//
// Why rate limiting precedes body parsing.
//
// Parsing buffers up to 1MB.
//
// Reading the body of a request destined for rejection would let a flooding client keep spending gateway memory.
//
// So rejections happen before that cost is paid.
func (s *Server) chatCompletions(w http.ResponseWriter, r *http.Request) {
	// The latency series start here, at entry, and not where the proxy stage begins (issue #709).
	// Starting later left authentication, the policy lookup, the rate-limit decision, the body read and routing out of a series whose panel said end-to-end.
	entry := time.Now()
	// Deferred first, so it runs last: after the request record's done line and every other deferred step, which is as close to the handler's return as the handler can observe.
	lat := &returnLatency{entry: entry}
	defer lat.observe()
	// The root span is opened before anything else so every step below is its child.
	rs, w := s.startRequestSpan(w, r)
	defer rs.finish()
	span := rs.span
	tr, w := s.startTrace(w)
	defer tr.finish()
	ut, w := s.startUsage(w)
	defer ut.finish()
	// Installed here so the finish line reads the status the client was sent on every way out.
	cw := &codeWriter{ResponseWriter: w, code: http.StatusOK}
	w = cw

	// 1. request id: reuse a caller-supplied id when present.
	//
	// Why an incoming id is reused.
	//
	// Keeping it is what stitches the caller's traces and ours together.
	//
	// Always minting a new one would sever that link.
	rid := r.Header.Get("X-Request-Id")
	if rid == "" {
		rid = newRequestID()
	}
	// Set it on both the response and the upstream request.
	//
	// Response-only leaves the request unfindable in upstream logs, and request-only leaves the client unable to quote its own id.
	w.Header().Set("X-Request-Id", rid)
	r.Header.Set("X-Request-Id", rid)
	tr.identify(rid)
	tr.traceOf(span)
	span.SetAttributes(boundedString("gateway.request_id", rid))
	ut.identify(rid)
	ut.traceOf(span.SpanContext())
	rl := s.startRequestLog(rs, ut, cw, rid)
	defer rl.finish()
	ctx := rs.ctx

	// 2. Resolve the API key to a tenant.
	st := rs.stage(stageAuth)
	tenant, ok, err := s.resolveTenant(st.ctx, r)
	st.endWith(err)
	if err != nil {
		// 503, not 401.
		// The gateway could not establish whether this key is valid, and answering Unauthorized asserts
		// that it did — for every tenant at once, since they all read the same Secret.
		// An operator seeing a fleet of 401s rotates credentials; one seeing 503s looks at the cluster.
		log.FromContext(ctx).Error(err, "cannot read the api-keys secret")
		s.fail(w, "", "", http.StatusServiceUnavailable)
		return
	}
	if !ok {
		// RFC 9110 requires a 401 to carry the challenge, so a client can tell which credential was wanted.
		w.Header().Set("WWW-Authenticate", `Bearer realm="gateway"`)
		s.fail(w, "", "", http.StatusUnauthorized)
		return
	}
	tr.tenant(tenant)
	span.SetAttributes(boundedString("gateway.tenant", tenant))
	ut.tenant(tenant)
	ctx = rl.accepted(tenant)
	// Checked as soon as the tenant is known and before its body is read, so a tenant over its share costs one answer.
	if !s.replica.enterTenant(tenant) {
		s.refuseReplica(w, tenant, codeReplicaTenantFull)
		return
	}
	defer s.replica.leaveTenant(tenant)

	// 3. Find the tenant's GPUQuotaPolicy.
	//
	// errors.Is separates "no policy" (an ordinary outcome) from a broken read.
	//
	// Conflating them would show an apiserver outage as a 403 and send operators hunting through policy config.
	st = rs.stage(stagePolicy)
	policy, err := s.policyForTenant(st.ctx, tenant)
	st.endWith(err, ErrNoPolicy)
	if errors.Is(err, ErrNoPolicy) {
		s.fail(w, tenant, "", http.StatusForbidden)
		return
	}
	if err != nil {
		// The lookup itself failed.
		//
		// This is not the client's fault.
		log.FromContext(ctx).Error(err, "policy lookup failed")
		s.fail(w, tenant, "", http.StatusBadGateway)
		return
	}

	// 4. Take a token from the tenant's bucket.
	if !s.takeRateToken(ctx, rs, w, tenant, policy) {
		return
	}

	// 5. Extract admission metadata and recover the body.
	//
	// Malformed JSON, a missing model, and an oversized body all land here.
	//
	// All three are the client's to fix.
	st = rs.stage(stageBody)
	body, meta, err := readRequestMeta(r, s.enforceBenchmarkProfile)
	st.end()
	if err != nil {
		s.fail(w, tenant, "", requestMetaStatus(err))
		return
	}
	// Put the body back, or the upstream receives an empty one.
	//
	// GetBody is set from the same factory, which is what lets the shared connection pool recover from the one stale-connection case Go will retry for a POST.
	//
	// When the Transport picks an idle connection the upstream has already closed and the write fails having sent nothing, http.Transport retries on a fresh connection if and only if it can rewind the body.
	//
	// A proxied request has no GetBody of its own, since the server side never sets one, so without this line that case reaches the client as a 502 despite nothing having been sent upstream.
	//
	// It does not make the pool immune to a stale connection: once bytes are on the wire, Go refuses to replay a POST at all (see readRequestMeta).
	r.GetBody = body
	ut.model(meta.Model)
	// From here a request that asked for a stream is counted once by how it ended, refusals included (slo.go).
	so, w := traceStream(w, r, entry, tenant, meta.Stream)
	defer so.finish()
	tr.streamed(meta.Stream, so)
	tr.correlate(meta.Correlation)
	// The factory reads from a buffer already in memory, so it has no failure mode and there is no error path to take here.
	r.Body, _ = r.GetBody()
	// The correlation field is the gateway's, so the engine never sees it, whether or not diagnostics are on.
	if meta.HasCorrelation {
		if err := stripCorrelation(r); err != nil {
			s.fail(w, tenant, unresolvedModelLabel, http.StatusBadRequest)
			return
		}
		// The body a held request keeps is the rewritten one, so that is the length the hold budget is charged.
		// The field's text has been read by now, and is dropped so that the request keeps nothing the charge leaves out.
		meta.BodyBytes, meta.Correlation = r.ContentLength, ""
	}
	if !s.capOutput(w, r, tenant, policy, &meta) {
		return
	}
	// The arrival record is synced before admission, so a request the gateway goes on to admit always has one.
	// A record that cannot be written refuses the request: serving it would leave work the measurement cannot see.
	began := time.Now()
	err = tr.arrived()
	tr.observeRecordStage(began)
	if err != nil {
		log.FromContext(ctx).Error(err, "cannot write the request record")
		// The model has not been resolved yet, so its name is not a label value (unresolvedModelLabel).
		s.fail(w, tenant, unresolvedModelLabel, http.StatusServiceUnavailable)
		return
	}

	// 6. Resolve the model to a backend.
	span.SetAttributes(boundedString("gateway.model", meta.Model))
	st = rs.stage(stageBackendLookup)
	targets, err := s.resolveBackend(st.ctx, policy, meta.Model)
	st.endWith(err, ErrNoRoute)
	if errors.Is(err, ErrNoRoute) {
		// An ordinary "no such model" outcome, so Info rather than Error.
		//
		// It is logged at all because the metric now records the sentinel label, and without this line the requested name would survive nowhere the operator can reach it.
		// The name is the caller's own text and may be a prompt, so its key is one the incident store does not keep.
		log.FromContext(ctx).Info("no backend for model", "requested_model", boundID(meta.Model))
		s.failUnresolvedModel(w, tenant, meta.Model, http.StatusNotFound)
		return
	}
	if errors.Is(err, errTLSRequired) {
		log.FromContext(ctx).Error(err, "only plain deployments are left for a model that asks for mutual TLS; refusing", "model", meta.Model)
		requests.WithLabelValues(tenant, meta.Model, strconv.Itoa(http.StatusServiceUnavailable)).Inc()
		writeJSONErrorCode(w, http.StatusServiceUnavailable, enginetls.CodeRequired, tlsRequiredMessage)
		return
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "backend lookup failed")
		s.failUnresolvedModel(w, tenant, meta.Model, http.StatusBadGateway)
		return
	}
	so.resolved(meta.Model)
	// Refused before routing, so a refused request leaves nothing in the prefix index or the outstanding counts.
	// 503 without Retry-After, because the same request is refused again until the deployment changes.
	if feature := s.singleGatewayFeature(targets); feature != "" {
		log.FromContext(ctx).Error(nil, "a per-process feature cannot run with the shared rate limit store; refusing",
			"feature", feature, "model", meta.Model)
		singleGatewayRefusals.WithLabelValues(feature).Inc()
		requests.WithLabelValues(tenant, meta.Model, strconv.Itoa(http.StatusServiceUnavailable)).Inc()
		writeJSONErrorCode(w, http.StatusServiceUnavailable, "single_gateway_required",
			feature+" keeps its state in one gateway process; serve this model through a single-replica gateway on the memory store")
		return
	}

	// The reachable set is decided ONCE, here, and every stage below sees the same slice.
	//
	// tryBackends caps attempts at maxBackendAttempts and used to apply that cap itself, on its own copy.
	// That was invisible while admission only ever consulted targets[0].
	// Once admission started asking every candidate, a third backend the request could never reach could reject it on
	// its own pressure — a refusal attributable to a machine that was never going to serve.
	// Registration has the same problem in the other direction: a scraper started for a backend outside the reachable
	// set is telemetry nothing can act on.
	// A routing policy chooses the head before anything else looks at the list, so admission, priority binding and the
	// attempt cap all see the backend the request will actually be sent to first. routingPolicyFor returns none when
	// any candidate is HoldCap, so the HoldCap step below is unchanged wherever it can matter.
	st = rs.stage(stageRouting)
	targets, routed := s.route(ctx, w, targets, tenant, meta.Model, meta.EstInputTokens, body)
	// Released on every way out, refused requests included: an outstanding count that a refusal left raised would
	// steer every later request away from a backend that is doing nothing.
	defer routed.done()
	// HoldCap backends are taken out of the tail before the cap, so the attempts the cap allows go to backends a fallback may enter.
	// Capping first would spend the second attempt on a HoldCap backend that is then dropped, and a plain backend after it would never be tried.
	targets = reachableTargets(targets)
	routingAttributes(st.span, targets)
	st.end()

	// 7. Admission control: decide whether the request may proceed.
	//
	// Design rationale (design spec Pipeline placement section): this sits after backend resolution and before the proxy handoff, so an unroutable model (404, step 6) never consumes admission budget, while every request that will actually reach a backend is metered before it does.
	//
	// tier comes from the policy already fetched in step 3, not from the request, since tier is a property of the tenant's contract rather than something a caller can assert about itself.
	tier := tierForPolicy(policy)
	// The tier travels on the response so a replay's evidence records what the gateway decided rather than
	// what the client assumed.
	//
	// The eligible population is tier == standard AND input over the threshold, and a raw row carried only
	// the input estimate -- so the report scored the population on half the rule and agreed with the gateway
	// by luck, the sole premium tenant happening to send prompts far below the threshold.
	// Set before the admission stage, so a refused request carries it too: a request that was never admitted
	// is exactly the one whose population membership decides whether the guard is being scored fairly.
	w.Header().Set(HeaderAdmissionTier, tier)
	admitter, mode, holdCap := s.admissionFor(targets)
	if holdCap && s.refuseHoldCapShape(w, tenant, meta, tier) {
		return
	}
	// The latency series started here until issue #709 moved them to entry; admission is still inside them, because
	// an admitter may hold the request: serial-prefill queues a standard request for its turn, and a timer started
	// after it would report a request held 20 s before a fast backend as fast (review of 197bd12).
	// The hold itself is observed on its own as admission_wait_seconds, timed from here.
	start := time.Now()
	tr.deciding(start)
	ad := rs.child(spanAdmission, "admission", attribute.String("admission.mode", string(mode)), attribute.String("admission.tier", tier))
	res, admit, reason := decideAdmission(ad.ctx, admitter, meta, targets, tenant, tier)
	ad.span.SetAttributes(attribute.Bool("admission.admitted", admit), attribute.String("admission.reason", reason))
	ad.end()
	admissionOutcome := "admit"
	if !admit {
		admissionOutcome = "refuse"
	}
	admissionWait.WithLabelValues(tenant, admissionOutcome).Observe(time.Since(start).Seconds())
	// Released on every way out from here: a refusal holds nothing, and an admitted request that errors, is
	// cancelled or completes gives back whatever it still holds.
	// The trace stamps the prefill release here when no body byte released it first.
	defer tr.releaseAtEnd(res)()
	decision := "admit"
	if !admit {
		decision = "reject"
	}
	tr.decided(tier, decision, reason)
	rl.decided(reason)
	// The reason travels on every decision, not only refusals.
	//
	// An admit had none, so four different facts about arm C arrived as one: a backend the guard never
	// registered, telemetry too stale to read, a backend under no pressure, and a caller outside the gated
	// population.
	// The first two mean the guard was bypassed -- a run spent entirely in them is arm A under arm C's
	// name, reporting as a clean scientific FAIL with nothing in the evidence to say otherwise.
	if reason != "" {
		w.Header().Set(HeaderAdmissionReason, reason)
	}
	// The numbers the decision was made from, when the operator asked for them and the mode has any.
	if s.reportBackendState {
		reportObserved(w, admitter, targets)
	}
	// Recorded for every request, admitted or not, so the admit rate and admitted-vs-offered token fraction can both be read straight off these two series without diffing against requests_total.
	admissionDecisions.WithLabelValues(string(mode), tenant, meta.Model, decision, reason).Inc()
	admissionInputTokens.WithLabelValues(string(mode), tenant, decision).Add(float64(meta.EstInputTokens))
	if !admit {
		s.refuseAdmission(w, tenant, meta.Model, reason)
		return
	}
	// Who serves is settled and the in-flight slot is taken here, and the token budget is asked while it is held, the last places a request can be refused.
	pl, lease, ok := s.placeAndReserve(rs, w, r, newGrant(targets, pinnedToHead(res, reason)), tenant, meta.Model, s.openCap(tenant, policy))
	// Both run on every way out, the pick last: one that was finished below is left as it is.
	defer pl.abandon()
	defer lease.Release()
	// Read once here, after every wait, so the question, the count and the charge agree on whether the tenant has a rate.
	rate := s.tokenRateNow(ctx, tenant, tokenRateOf(policy))
	// A token rate is charged with the engine's count, which has to be asked for and read also when no ledger is kept.
	ut = ut.metered(rate.PerMinute)
	// Runs before the slot above is given back, and also when the response ends in a panic.
	defer s.chargeTokens(ctx, ut, tenant, rate)
	ok = ok && s.holdToTokenRate(rs, w, tenant, meta.Model, rate)
	if !ok {
		// The picker, the in-flight cap or the token rate refused, so no backend is asked and the head's bucket gets its tokens back.
		// A reservation needs nothing here, because the deferred release above already returns it.
		refundAdmission(admitter, meta, targets[0], reason, start)
		return
	}
	targets = pl.targets

	// Bound only after admission, so a refused request is never rewritten, and before the handoff, so every attempt on
	// every backend carries the same priority.
	// Judged on the backends the request may still be sent to: a reservation pins it to the head, and a fallback it can
	// no longer reach must not keep it unbound.
	if err := s.settlePriority(w, r, tr, meta, tier, holdCap, targets); err != nil {
		s.fail(w, tenant, meta.Model, http.StatusInternalServerError)
		return
	}
	// Rewritten after admission for the same reason as the priority: a refused request is never rewritten.
	if err := ut.requestUsage(r, meta, allCountWhileRunning(targets)); err != nil {
		s.fail(w, tenant, meta.Model, http.StatusInternalServerError)
		return
	}

	// 8. From here the response is the upstream's, passed through rather than composed.
	onFirstBody, onBody := responseHooks(r, tr, res)
	onBody = ut.observe(onBody)
	// The attempt runs under its own context so the idle bound can end it; cancelling it closes the upstream
	// connection, the body copy fails, and every deferred release runs as for any other upstream failure.
	clientCtx := r.Context()
	// Derived from ctx rather than from the client's context directly, so the upstream span is a child of the request span.
	// ctx is itself derived from the client's context, so a client that leaves still cancels the attempt.
	// The cause says which of the gateway's own endings it was, for an attempt that had not been answered yet.
	attemptCtx, endAttempt := context.WithCancelCause(ctx)
	cancelAttempt := func() { endAttempt(nil) }
	defer cancelAttempt()
	r = r.WithContext(attemptCtx)
	// Logged, because the client then sees its stream end with the 200 it already had, and nothing else says why.
	// Flagged too, so a response it cut can be told apart from one its client or upstream cut.
	var idleExpired atomic.Bool
	// Either ending below also bounds the write to the client, so a client that is not reading cannot keep the handler.
	wc := newClientWriteCut(w)
	defer wc.stop()
	idle := newIdleWatch(s.bodyIdleBound(), func() {
		log.FromContext(ctx).Info("ending a response its upstream left silent past the idle bound",
			"bound", s.bodyIdleBound().String())
		idleExpired.Store(true)
		so.end(endCut)
		wc.cut()
		cancelAttempt()
	})
	defer idle.stop()
	leaseLost, stopLeaseWatch := watchLeaseLoss(lease, func() { so.end(endCut); wc.cut(); endAttempt(errLeaseLost) })
	defer stopLeaseWatch()
	tw := &eventTailWriter{ResponseWriter: w, stall: wc}
	rec := &statusRecorder{ResponseWriter: ut.clientWriter(tw), code: http.StatusOK, onFirstBody: onFirstBody, onBody: onBody, onActivity: idle.touch,
		stream: newStreamTiming(entry, meta.Model)}
	// A request is pending prefill on its backend until its first content reaches the client, or until it ends
	// without any, which the deferred done above covers.
	rec.stream.onFirst = routed.firstContent
	so.follow(rec, tw)
	tr.watch(rec.stream)
	// Each candidate is tried until one answers, and the two conditions below are what make that safe rather
	// than merely useful.
	//
	// A retry is only possible while NOTHING has reached the client. Once the upstream has written a status
	// line or a token, the client is mid-response and a second backend cannot take over — it would splice two
	// answers together. att.wrote is that latch, and for a streaming response it closes on the first token.
	//
	// It also needs the request body back.
	// A POST is not replayable on its own, and this is exactly what r.GetBody was already installed for one
	// stage earlier: the factory reads from a buffer held in memory, so rewinding costs nothing and cannot
	// fail.
	// Without it there would be no second attempt to make.
	// The LAST failure code seen, kept so a request that ended without any backend answering is not published
	// as the recorder's seeded 200.
	// That happened on every cancelled request: the callback only wrote rec.code on a final attempt, the
	// guards inside tryBackends stopped the loop before any final attempt ran, and a request nobody served
	// went into requests_total as a success.
	lastFailure := 0
	urls := pl.urls()
	// Recorded here rather than after the call, because this is the last line at which the answer is still
	// "yes, the serving stack was asked" regardless of how the attempt turns out.
	// A counter incremented on the way out would miss a panic or a cancelled request and quietly shrink the
	// denominator it exists to be.
	backendAttempts.WithLabelValues(tenant, meta.Model).Inc()
	tr.handedOff()
	rl.forwarded(meta.Model, urls[0].Host)
	var advanced bool
	re := s.resendFor(targets, meta)
	// A stream that stops once it has started ends in ReverseProxy's abort panic under a real server, which used to unwind
	// past every line below: the request was missing from requests_total and recorded as a complete 200 (issue #571).
	// The panic is caught here, the bookkeeping runs, and it is raised again at the end so the client still sees an
	// aborted connection rather than a clean end that would pass a truncated answer off as whole.
	cut := cutShortCause(func() {
		advanced = tryBackendsObserved(rec, r, urls, tracedTransport{base: s.transportFor(ctx, w, pl), tracer: s.tracer()}, func(code int, final bool) {
			upstreamErrors.WithLabelValues(tenant, meta.Model).Inc()
			lastFailure = code
			routed.step.failed(clientCtx, leaseLost)
			if final {
				rec.code = code
			}
		}, func(i int) {
			routed.move(targets[i])
			rl.movedTo(urls[i].Host)
		}, re)
	}, clientCtx, &idleExpired, leaseLost)
	pl.grant.giveBack(admitter, meta, reason, start)
	cut = endLastEvent(ut, so, cut, func() string { return cutShortBy(clientCtx, &idleExpired, leaseLost, cutShortClient) })
	wc.settle(cut)
	endEventStreamWithError(tw, rec, cut)
	defer abortIfCutShort(cut)
	tr.cutShort(cut)
	rs.cutShort(cut)
	countCutShort(tenant, meta.Model, cut)
	rec.code = publishedCode(rec.answered, rec.code, lastFailure)
	routed.step.finish(clientCtx, leaseLost, rec.code, rec.answered, cut, pl.grant.ended.Load())
	s.resent(re, rs, tr, tenant, meta.Model, rec.code, cut)
	pl.pick.finish(rec.code, cut == "")
	so.proxied()
	tr.outcome(rec.code, rec.answered)
	ut.outcome(rec.code, cut)
	rl.outcome(rec.code, cut)
	if servedByFallback(advanced, rec.code) {
		backendFallbacks.WithLabelValues(tenant, meta.Model).Inc()
	}

	requests.WithLabelValues(tenant, meta.Model, strconv.Itoa(rec.code)).Inc()
	// Set here, so only a request handed to a backend is observed, the population backend_attempts_total counts.
	lat.rec, lat.model = rec, meta.Model
}

// returnLatency observes request_duration_seconds and time_to_first_byte_seconds when the handler returns.
//
// Observing them at the end of the proxy stage, as the handler once did, left out the deferred steps after it.
// With request recording on, the done line's write can wait behind another request's sync, and a response never flushed is still sitting in net/http's buffer through that wait, so a first byte stamped before it was early (review of 232f86a).
type returnLatency struct {
	entry time.Time
	rec   *statusRecorder
	model string
}

func (l *returnLatency) observe() {
	if l.rec == nil {
		return
	}
	// One clock reading ends both series, so a first byte stamped at the return can never come out later than the request it belongs to (review of #739).
	end := time.Now()
	// The handler returning means the response finished sending, for a stream that the stream closed.
	// This therefore measures the whole request rather than time-to-first-byte.
	requestDuration.WithLabelValues(l.model).Observe(end.Sub(l.entry).Seconds())
	// A response never flushed is sent by net/http as the handler returns, so it is stamped at the same instant.
	l.rec.settleFirstByte(end)
	// The same instant settles content written and never flushed, so the histograms never see it before the first byte.
	l.rec.stream.settle(end)
	// Observed only when a byte actually left for the client, because there is no such thing as the first-byte
	// latency of a response that had none.
	//
	// A refused dial, a header timeout and an already-cancelled context all end at proxy.go's ErrorHandler,
	// which writes a 502 or 504 envelope -- and that envelope is itself the first byte.
	// Probes for all three were run and each incremented the histogram.
	// An earlier version of this comment claimed the guard kept cancelled requests out of the quantile; that
	// was a story about the code rather than a reading of it, and the probe that disproved it is the reason
	// this paragraph exists.
	//
	// Since issue #709 the zero value is reached by one path: every write to the client returned an error, so
	// the connection took no byte and there is no first-byte latency to report.
	// A future ErrorHandler that declines to write a body would reach it too, through statusRecorder.answered.
	if !l.rec.firstByteAt.IsZero() {
		timeToFirstByte.WithLabelValues(l.model).Observe(l.rec.firstByteAt.Sub(l.entry).Seconds())
	}
}

// The pre-proxy stages, as the stage label of pre_proxy_seconds.
const (
	stageAuth          = "auth"
	stagePolicy        = "policy"
	stageRateLimit     = "rate_limit"
	stageBody          = "body"
	stageRequestRecord = "request_record"
	stageBackendLookup = "backend_lookup"
	stageRouting       = "routing"
)

// observeStage records how long one pre-proxy stage took, from began until now.
func observeStage(stage string, began time.Time) {
	preProxy.WithLabelValues(stage).Observe(time.Since(began).Seconds())
}

// observeRecordStage records the arrival record's write as a pre-proxy stage, only when requests are recorded.
//
// Without a recorder there is no write, and a near-zero sample would pull the stage's quantiles toward a step that never ran.
func (tr *requestTrace) observeRecordStage(began time.Time) {
	if tr != nil && tr.rec != nil {
		observeStage(stageRequestRecord, began)
	}
}

// route applies the routing policy every candidate agrees on, if any, and reports the decision on the response.
//
// It returns the candidates with the chosen backend first, and the decision, whose done releases the request's
// outstanding count, whose move follows it to a fallback, and whose firstContent releases its pending prefill; with no
// policy the candidates come back as they were and all three do nothing.
func (s *Server) route(ctx context.Context, w http.ResponseWriter, targets []*BackendRef, tenant, model string, input int,
	body func() (io.ReadCloser, error)) ([]*BackendRef, routingDecision) {
	// A release in steps declares a weight on its candidate, and while it does the weights choose the head.
	fresh := func() (stepView, bool) { return s.weightsNow(ctx, targets) }
	if ordered, dec, weighted := s.routerFor().routeByWeight(targets, model, fresh); weighted {
		dec.setHeaders(w.Header())
		return ordered, dec
	}
	policy := routingPolicyFor(targets)
	// The request was let in because the weights would choose, and they may have gone to zero since its candidates were read.
	// A policy that one process keeps for itself stays out of it then, and the order of the candidates is used.
	if s.sharedStore && (policy == platformv1.RoutingPolicyPrefixAffinity || policy == platformv1.RoutingPolicyPendingPrefill) {
		policy = ""
	}
	if policy == "" {
		return targets, routingDecision{done: func() {}, move: func(*BackendRef) {}, firstContent: func() {}}
	}
	ordered, dec := s.routerFor().route(targets, policy, tenant, model, input, func() routingText {
		rc, err := body()
		if err != nil {
			return routingText{}
		}
		raw, err := io.ReadAll(rc)
		if err != nil {
			return routingText{}
		}
		return routingPromptText(raw)
	})
	dec.setHeaders(w.Header())
	return ordered, dec
}

// reachableTargets is the candidates a request may be sent to, given the order routing left them in.
// HoldCap is applied before the attempt cap, so no attempt is spent on a backend that is then dropped.
// The served revision check uses it too, so it never vouches for a deployment no request can reach.
func reachableTargets(targets []*BackendRef) []*BackendRef {
	return capBackendAttempts(delegatedTargets(holdCapTargets(targets)))
}

// publishedCode is the status a finished proxy attempt should be counted under.
//
// answered is the recorder's latch: true once a backend wrote a status line or a byte of body. code is
// whatever the recorder currently holds, seeded to 200 before anything ran. lastFailure is the last status
// any attempt reported, or 0 if none did.
//
// Nothing reaching the client means no backend answered, and the seeded 200 would publish a failed request
// as a success.
// That is not hypothetical: it happened to every cancelled request, because the failure callback only wrote
// rec.code on a FINAL attempt and the guards inside tryBackends stopped the loop before any final attempt
// ran.
//
// The answered guard is load-bearing rather than defensive.
// A request whose first attempt failed and whose retry SUCCEEDED also leaves lastFailure set, and without
// the guard that genuine 200 would be overwritten by the failure it recovered from. reportObserved sets
// the backend-state header from the first target the admitter has numbers for.
func reportObserved(w http.ResponseWriter, admitter Admitter, targets []*BackendRef) {
	obs, ok := admitter.(admissionObserver)
	if !ok {
		return
	}
	for _, b := range targets {
		if st, has := obs.Observed(b); has {
			w.Header().Set(HeaderBackendState, formatBackendState(st))
			return
		}
	}
}

// responseHooks returns what releases the reservation as the response passes: at the first body byte, or, for a
// reservation held until the engine is generating, at the first complete event carrying a generated delta.
func responseHooks(r *http.Request, tr *requestTrace, res *reservation) (func(), func([]byte)) {
	if res == nil || !res.onContent {
		return tr.release(res), nil
	}
	// The watcher reads the body as it passes, so it must be plain text.
	// A client that asks for gzip itself would get a compressed stream the watcher cannot read, and the hold would
	// last the whole response (review of 64188a2).
	// Without the client's header, Go's transport negotiates compression on its own and hands the proxy a decoded
	// body.
	r.Header.Del("Accept-Encoding")
	// Released at the first complete event carrying a generated delta instead, seen by a watcher of its own rather than by streamTiming.
	// That watcher fires at the write, is not gated on status or content type, and released the arms already measured, so moving the release onto the stricter flush-time detector would change an admission behaviour, not just a measurement.
	// It also counts reasoning and tool-call deltas, which streamTiming's first content does not.
	var cw deltaWatcher
	release := tr.release(res)
	return nil, func(b []byte) {
		if cw.observe(b) {
			release()
		}
	}
}

func publishedCode(answered bool, code, lastFailure int) int {
	if !answered && lastFailure != 0 {
		return lastFailure
	}
	return code
}

// servedByFallback reports whether this request is one the fallback path rescued.
//
// advanced is tryBackends reporting that it REALLY tried another candidate, rather than the failure callback
// guessing.
// The callback fires before the retry guards run, so latching on it counted a fallback whenever a non-final
// attempt failed — including the cancelled requests where no retry ever happened, which the benchmark
// harness produces on every timeout.
//
// A successful status is required on top: a fallback that also failed is not a rescue, and counting it as
// one inverts what the ratio means.
// The range is 2xx and 3xx rather than everything below 500, because a 4xx from the spare means the request
// reached it and was refused on its own merits — the fallback path carried the request but never served an
// answer, and the metric's name says "served".
func servedByFallback(advanced bool, code int) bool {
	return advanced && code >= 200 && code < 400
}

// Handler is the serving mux on :8080.
//
// Why the method is part of the pattern (design spec Error codes section).
//
// Since Go 1.22 a ServeMux pattern may name a method.
//
// The mux therefore answers 405 for a right-path/wrong-method request and 404 for an unregistered path, without either being hand-written.
//
// Registering the bare path would let a GET fall into the pipeline and surface as 401 or 400 where 405 belongs.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Only this route is bounded: it is the one that reads a body and holds a request for as long as an engine answers.
	// The probe on this mux stays outside, because a replica that refused its probe for being full would be restarted for it.
	mux.HandleFunc("POST /v1/chat/completions", s.bounded(s.countedInLog(s.chatCompletions)))
	mux.HandleFunc("GET "+ModelsPath, s.modelsHandler)
	mux.HandleFunc("GET "+DiagnosticsPath+"{id}", s.diagnosticsHandler)
	mux.HandleFunc(ServedRevisionPath, s.servedRevisionHandler)
	mux.HandleFunc("/readyz", s.readyz)
	return mux
}

// MetricsHandler is the observability mux on :8081.
//
// Design rationale (design spec Components section): user traffic (:8080) and observability (:8081) are split across ports so /metrics stays cluster-internal.
//
// Per-tenant usage metrics would let a user infer other tenants' activity, so the split is mandatory.
//
// Both muxes serve /readyz so a probe on either port gets the same answer.
//
// Only /metrics is behind the optional bearer token.
// /readyz stays open because the kubelet's readiness and liveness probes hit it on this port and send no credentials, so gating it would keep the Pod unready and then restart it.
func (s *Server) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	metricsH := metricsHTTPHandler()
	if s.metricsTokenDigest != nil {
		metricsH = requireBearer(s.metricsTokenDigest, metricsH)
	}
	mux.Handle("/metrics", metricsH)
	if s.usage != nil {
		mux.Handle("/usage", s.usageHandler())
		mux.Handle("/usage/records", s.usageExportHandler())
	}
	mux.HandleFunc("/readyz", s.readyz)
	return mux
}

// operatorServices selects what the operator labels every object it renders for serving with.
var operatorServices = labels.SelectorFromSet(labels.Set{"app.kubernetes.io/managed-by": "gpu-platform-control-plane"})

// VerifyEndpointPickers has the gateway check each endpoint picker's certificate against the CA in a PEM file, for the name <picker>.<namespace>.svc.
// Without it any certificate is accepted, which is all a picker that signs its own can offer.
func (s *Server) VerifyEndpointPickers(caFile string) error {
	pem, err := os.ReadFile(caFile) //nolint:gosec // the operator of the gateway names this file
	if err != nil {
		return fmt.Errorf("read the endpoint pickers' CA: %w", err)
	}
	roots := x509.NewCertPool()
	// A file without a certificate would otherwise refuse every picker one request at a time.
	if !roots.AppendCertsFromPEM(pem) {
		return fmt.Errorf("the endpoint pickers' CA file %s holds no PEM certificate", caFile)
	}
	s.pickers.roots = roots
	return nil
}

// NewCache builds a scoped cache over the gateway's read set plus a delegating client that reads the cache and writes the apiserver.
//
// It registers the model-name field indexer used for routing.
func NewCache(ctx context.Context, cfg *rest.Config, scheme *runtime.Scheme, namespace, secretName string) (cache.Cache, client.Client, error) {
	ca, err := cache.New(cfg, cache.Options{
		Scheme:           scheme,
		DefaultTransform: cache.TransformStripManagedFields(),
		// A read of a kind not registered below fails rather than starting an informer and waiting for it, so a
		// new read on the request path cannot quietly bring the first-request stall back (v22 review, finding 6).
		ReaderFailOnMissingInformer: true,
		// Watch Secrets only in the namespace the gateway runs in.
		//
		// Why the scope matters (it is what the design spec's Components section means by "scoped cache").
		//
		// controller-runtime caches every namespace when no scope is given (cache.Options docs: "An empty map ... means that all namespaces will be cached").
		//
		// Unscoped, the gateway would hold every Secret in the cluster in memory.
		//
		// That includes other components' credentials and TLS private keys.
		//
		// It is the one component taking external traffic directly, so a compromise would leak all of it.
		//
		// It needs exactly one Secret, so the watch is confined to that Secret's namespace and, by a field selector, to its name.
		//
		// The namespace alone was not enough: the webhook's serving certificate can live beside the api-keys Secret, and the
		// gateway cached its private key for no reason.
		//
		// This must stay in step with RBAC.
		//
		// config/gateway/rbac.yaml grants secrets reads through a Role in the gateway namespace, limited by resourceNames to this
		// one Secret.
		// The apiserver authorizes a list or watch against resourceNames only when it carries this metadata.name selector, so the
		// selector is what lets the narrower Role sync at all.
		//
		// Without this scope the cache tries to list/watch secrets it may not read, is denied, and never syncs, so readiness never opens.
		//
		// The gateway then serves nothing.
		//
		// InferenceDeployment is deliberately absent.
		//
		// Tenants live in different namespaces and the gateway must serve any of them, so its scope cannot be narrowed ahead of time.
		//
		// GPUQuotaPolicy is cluster-scoped and has no namespace to begin with.
		ByObject: map[client.Object]cache.ByObject{
			// Only the Services the operator writes, whose labels Kubernetes copies onto their slices: the engines' and the endpoint pickers'.
			// Without the selector the gateway would hold the address of every Pod behind any Service in the cluster.
			&discoveryv1.EndpointSlice{}: {Label: operatorServices},
			&corev1.Secret{}: {
				Namespaces: map[string]cache.Config{
					namespace: {FieldSelector: fields.OneTermEqualSelector("metadata.name", secretName)},
				},
			},
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("new cache: %w", err)
	}
	// Index InferenceDeployment by its served model name for routing lookups.
	if err := ca.IndexField(ctx, &platformv1.InferenceDeployment{}, ModelNameIndex, func(o client.Object) []string {
		return []string{o.(*platformv1.InferenceDeployment).Spec.Model.Name}
	}); err != nil {
		return nil, nil, fmt.Errorf("index %s: %w", ModelNameIndex, err)
	}
	// Index GPUQuotaPolicy by tenant, so a request reads its tenant's policies and not every policy.
	if err := ca.IndexField(ctx, &platformv1.GPUQuotaPolicy{}, PolicyTenantIndex, PolicyTenantIndexer); err != nil {
		return nil, nil, fmt.Errorf("index %s: %w", PolicyTenantIndex, err)
	}
	// Every kind the request path reads is registered here, before Start, so it starts with the cache and
	// WaitForCacheSync, which flips readiness, waits for it.
	// The index above registered InferenceDeployment; Secret and GPUQuotaPolicy were left to their first read, so the
	// gateway reported ready with neither cached and its first requests each waited for an informer to start and sync,
	// about one 100 ms sync poll per kind.
	// The pilot measured that as 103 and 204 ms of dispatch lag on the first one or two requests of every cell (design
	// page, "Pilot results, 2026-10-09").
	for _, o := range []client.Object{&corev1.Secret{}, &platformv1.GPUQuotaPolicy{}, &discoveryv1.EndpointSlice{}} {
		if _, err := ca.GetInformer(ctx, o); err != nil {
			return nil, nil, fmt.Errorf("register the %T informer before start: %w", o, err)
		}
	}
	cl, err := client.New(cfg, client.Options{Scheme: scheme, Cache: &client.CacheOptions{Reader: ca}})
	if err != nil {
		return nil, nil, fmt.Errorf("new delegating client: %w", err)
	}
	return ca, cl, nil
}

// admitCandidates registers every backend that could serve this request and meters the one that will be
// tried first.
//
// The two halves take different sets, and that asymmetry is the point rather than an inconsistency.
//
// EVERY candidate is registered, because registration starts a telemetry scraper and a backend that can serve
// traffic has to be observable before it does.
// Registering only the head meant that when the head went down its scraper hit the same dead Service, its
// snapshot went stale, and the kv-aware guard — which fails OPEN on staleness — admitted everything, while the
// spare absorbing all of the traffic had no scraper at all.
// The guard went blind exactly when fallback made it matter, and nothing reported it, because every request
// still succeeded.
// Register is idempotent, so this starts a scraper only the first time a backend is seen.
//
// WHICH candidates are ASKED depends on whether asking costs anything.
//
// Asking only the head was wrong in the same shape as registering only the head, and for the same reason.
// Admission runs before any attempt, so it cannot know which backend will serve; the head is merely the one
// that will be TRIED first.
// When the head is unreachable its telemetry goes stale, the kv-aware guard bypasses on staleness —
// correctly, since refusing traffic on a number nobody could read would be worse — and the request then
// travels to a spare that was never consulted.
// The guard is at its most permissive exactly when the backend under real pressure is the one about to
// receive the request.
//
// So a stateless admitter is asked about every candidate, and one dissent rejects.
// It is the conservative reading and deliberately so: a request is admitted only if every backend it could
// reach would take it.
// The cost is that a loaded spare can now shed a long standard-tier request the head would have served.
// That costs something only while a spare is genuinely under KV pressure, which on this routing table means
// it is already absorbing traffic.
//
// A STATEFUL admitter is still asked once, about the head. static-cap's Admit spends EstInputTokens from a
// per-backend limiter, so asking it about each candidate would bill one request several times and the arm
// would stop measuring offered load.
// One request, one charge, decided up front. forwardTargets is the candidate list a request may be
// forwarded to.
//
// A request admission charged to the head goes only to the head.
// Falling back to another would put its work on a backend whose holds or bucket never counted it, and that
// backend's cap could be exceeded there (found by review for reservations, and again on 2026-11-07 for
// static-cap's bucket); any other request keeps the fallback path.
func forwardTargets(pinned bool, targets []*BackendRef) []*BackendRef {
	if pinned {
		return targets[:1]
	}
	return targets
}

// pinnedToHead reports whether admission charged this request to the head backend: a reservation holds on it, or
// static-cap spent the head's tokens on it.
func pinnedToHead(res *reservation, reason string) bool {
	return res != nil || reason == reasonWithinBudget
}

// decideAdmission asks a reserving admitter through Reserve, never Admit, so an admission always carries its
// hold, and every other admitter through admitCandidates.
//
// The hold is on the first candidate, the backend the request is sent to unless that one fails.
func decideAdmission(ctx context.Context, admitter Admitter, meta RequestMeta, targets []*BackendRef,
	tenant, tier string) (*reservation, bool, string) {
	if rv, ok := admitter.(reserver); ok {
		return rv.Reserve(ctx, meta, targets[0], tenant, tier)
	}
	admit, reason := admitCandidates(ctx, admitter, meta, targets, tenant, tier)
	return nil, admit, reason
}

func admitCandidates(ctx context.Context, admitter Admitter, meta RequestMeta,
	targets []*BackendRef, tenant, tier string) (bool, string) {
	if reg, ok := admitter.(backendRegistrar); ok {
		for _, t := range targets {
			reg.RegisterBackend(t)
		}
	}
	if _, stateless := admitter.(statelessAdmitter); !stateless {
		return admitter.Admit(ctx, meta, targets[0], tenant, tier)
	}
	// An admit keeps a reason too: the head's, unless some candidate was admitted only because the guard could not
	// read it, which is reported instead, since a bypass anywhere means the request was not judged everywhere it may go.
	admitReason := ""
	for i, t := range targets {
		ok, reason := admitter.Admit(ctx, meta, t, tenant, tier)
		if !ok {
			return false, reason
		}
		if i == 0 || (guardBypassed(reason) && !guardBypassed(admitReason)) {
			admitReason = reason
		}
	}
	return true, admitReason
}

// guardBypassed reports whether an admit reason means the guard did not judge the backend at all.
func guardBypassed(reason string) bool {
	return reason == reasonBackendUnregistered || reason == reasonTelemetryStale || reason == reasonMultipleEngines
}
