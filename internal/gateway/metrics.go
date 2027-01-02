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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	// metrics is controller-runtime's global registry, which this project's controllers already use.
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// metricPrefix namespaces every series this component exposes.
//
// This string is a contract, not a preference (docs/05 Minimum metrics section).
//
// The doc pins the four series to gpuaas_gateway_, and dashboards and alert rules query those exact strings.
//
// Change it and the gateway still works perfectly while the graphs go empty, with nothing in the code to show why.
//
// The "metric names" spec in proxy_test.go transcribes the doc's names to hold this constant in place.
//
// The reason for having a prefix at all is Prometheus convention.
//
// It selects the whole component's series with one match and keeps these names from colliding with the controllers' metrics on the same registry.
const metricPrefix = "gpuaas_gateway_"

// The four series the gateway exposes.
//
// Label rationale (design spec Observability section).
//
// tenant and model make "who used which model, how much" directly aggregatable, which is the input to billing and capacity planning.
//
// Unbounded-cardinality values (request ids, API keys) are never labels, since they would explode the series count.
var (
	// requests counts handled requests by tenant, model, and status code.
	//
	// The code label separates success from failure in one series, answering "are 429s spiking?" directly.
	requests = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "requests_total",
			Help: "Total gateway requests by tenant, model, and response code.",
		},
		[]string{"tenant", "model", "code"},
	)

	// requestDuration observes request latency in seconds, from the handler's entry to its return.
	//
	// It starts at entry, before authentication, the policy lookup, the rate-limit decision, the body read and routing (issue #709).
	// It used to start just before admission, so a slow policy lookup or Redis call was in no latency series at all, while the panel above it said end-to-end.
	// The name is kept rather than versioned because the new interval is the one the name and the panels always claimed; series from before the change read low by the pre-proxy time.
	//
	// A histogram rather than a counter: an average hides "mostly fast, a few terrible", and latency SLOs are always stated as quantiles, which need the distribution.
	//
	// The buckets are custom because DefBuckets tops out at 10s, tuned for ordinary web requests.
	//
	// Token generation routinely runs far longer, so the range extends to 120s; too low a ceiling piles every slow request into +Inf and makes p99 uncomputable.
	//
	// It and the three latency histograms below carry no tenant label.
	// A histogram is one series per bucket, so by tenant the four came to 61 series for every tenant and model on every
	// replica, and nothing ever removed one.
	// No rule, dashboard panel or console query in this repository read them by tenant.
	// A tenant's own total latency is still in the request lines, as duration_ms on the finished line.
	// Its first-content time and chunk gaps as series of their own are given up.
	// The counters keep their tenant label, because a counter is one series and billing and the rate-limit panels read it.
	requestDuration = promauto.With(metrics.Registry).NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    metricPrefix + "request_duration_seconds",
			Help:    "Seconds from the gateway handler's entry to its return, by model, over requests handed to a backend.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120},
		},
		[]string{"model"},
	)

	// NOTHING IN THIS PROCESS CONSUMES AN ERROR BUDGET, and no gate or autoscaler reads the latency series below.
	//
	// Stated here rather than only in a design document because a reader arriving at a latency histogram reasonably assumes something acts on it.
	// One of them has a reader: the burn-rate alerts in config/prometheus/gateway_slo_rules.yaml read time_to_first_content_seconds, against a lab objective and not a promise (issue #1018).
	// 실행/W04-사전등록.md:18 says why it is no more than that: this project has no user and no product owner.
	//
	// A release that waits for the budget is still missing.
	// Until one exists, docs/02_CONTROL_PLANE_API.md:75's advertised InferenceDeployment.spec.slo stays
	// unbuilt on purpose: a field whose value nothing reads is a schema to honour forever in exchange for
	// nothing.
	// See docs/superpowers/specs/2026-09-21-the-five-decisions-settled.md.

	// timeToFirstByte observes how long the gateway took to hand ANY byte of the response to the client's connection.
	//
	// It is gateway-side: a flush that returned means the bytes left for the socket, not that the client read them, so network time to the client is not in it (review of #739).
	// Its end is measured for a flushed response and estimated for one never flushed, which is stamped at the handler's return because that is when net/http sends it.
	//
	// Both ends were moved by issue #709.
	// It starts at the handler's entry, as requestDuration does.
	// It ends after the first flush to the client returned without error, or just before the handler returns for a response never flushed; it used to end before the header was even sent, so a slow client socket was invisible here.
	// The handler's entry is after net/http read the request headers, so a client still waits a little longer than this.
	//
	// requestDuration cannot stand in for it.
	// That one is observed after ServeHTTP returns, so for a stream it measures until the stream closed and is
	// dominated by how many tokens were asked for: two models whose serving begins equally fast differ there
	// entirely because of output length.
	//
	// This is first BYTE, not first token, and the distinction is not pedantic -- the headers precede the first
	// token on a streaming response, so this is a LOWER bound on time-to-first-token.
	// That makes it usable for one honest statement and no more: a request over the bar here had certainly not
	// produced a token by then.
	// A request under it may still have been slow to its first token.
	//
	// A gateway-authored error counts too, and that is not a defect.
	// A 502 or 504 envelope from proxy.go's ErrorHandler is a byte the client received, so it lands here with
	// a genuine latency.
	// Excluding it would mean the series silently described only successes, and a first-byte figure that
	// improves when the backend starts failing is worse than none.
	//
	// The buckets are finer than requestDuration's and stop at 30s, because a first byte that has not arrived in
	// half a minute is a failure rather than a slow success, and spending edges above that buys resolution where
	// no decision lives. 1.5 is an edge on purpose: docs/02_CONTROL_PLANE_API.md:75 advertises ttftP95Ms: 1500,
	// so the fraction at that value is COUNTED rather than interpolated between neighbours -- which is the
	// difference between reporting a measurement and reporting an estimate of one.
	// Putting the edge there fixes no threshold;
	// docs/superpowers/specs/2026-09-21-what-a-violation-would-have-to-mean.md still declines to set a bar, and
	// no alert reads this series.
	//
	// admissionWait is how long the admission decision took, which for a holding
	// admitter is how long the request was held; it is part of request_duration_seconds and
	// time_to_first_byte_seconds too, which start before it.
	// It is not a stage of pre_proxy_seconds, so the two never count the same hold twice.
	admissionWait = promauto.With(metrics.Registry).NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    metricPrefix + "admission_wait_seconds",
			Help:    "Seconds the admission decision took, by tenant and outcome; for serial-prefill, the time a request was held.",
			Buckets: []float64{0.001, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 25, 30},
		},
		[]string{"tenant", "outcome"},
	)

	timeToFirstByte = promauto.With(metrics.Registry).NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    metricPrefix + "time_to_first_byte_seconds",
			Help:    "Seconds from the gateway handler's entry to its first successful flush toward the client (the handler's return for a response never flushed), by model; gateway-side, not client receipt; a lower bound on time-to-first-token.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 1.5, 2.5, 5, 10, 30},
		},
		[]string{"model"},
	)

	// timeToFirstContent observes how long the gateway took to flush the first server-sent event that carries generated content.
	//
	// time_to_first_byte_seconds closes on the header flush, before any token exists, so it is only a lower bound on time to first token.
	// This one closes on the first event with a non-empty choices[].delta.content or choices[].text, which a role-only first chunk does not have (streamtiming.go says exactly what counts).
	// It starts at the handler's entry like time_to_first_byte_seconds, and the first content cannot leave before the first byte, so this one is never the smaller of the two for a request.
	// It is still gateway-side: the flush returned, and network time to the client is not in it.
	// It is observed only for a 2xx text/event-stream response, so a non-streaming completion, an upstream error and a request whose client left before the first content event add nothing.
	//
	// The buckets are time_to_first_byte_seconds' own, so the two can be compared at the same le without interpolating either.
	// That keeps 1.5 as an edge, where docs/02_CONTROL_PLANE_API.md:75 puts its example ttftP95Ms: 1500, and it stops at 30s for the same reason: a first token that has not come in half a minute is a failure, not a slow success.
	timeToFirstContent = promauto.With(metrics.Registry).NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    metricPrefix + "time_to_first_content_seconds",
			Help:    "Seconds from the gateway handler's entry to the successful flush of the first server-sent event carrying non-empty content or text, by model; 2xx event streams only; gateway-side, not client receipt.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 1.5, 2.5, 5, 10, 30},
		},
		[]string{"model"},
	)

	// interChunkGap observes the time between the flushes of consecutive content-bearing events of one streamed response.
	//
	// It is not time per output token.
	// One event can carry several tokens when the engine batches its detokenized output or accepts several speculative tokens at once, so a gap can span more than one token.
	// Events that one flush sent together are observed with a gap of zero, because the client received them at the same instant.
	// With n > 1 the choices' events interleave, and a gap is taken between consecutive events whichever choice they belong to.
	//
	// The buckets are dense between 10ms and 150ms, where a decode step of a served model normally falls.
	// 0.1 is an edge because docs/02_CONTROL_PLANE_API.md:75 puts its example tpotP95Ms: 100 there, so the fraction under it is counted rather than interpolated.
	// The 1ms edge separates events that arrived together from real decode steps, and the edges up to 5s show stalls such as a preemption or a long prefill scheduled into the same batch.
	interChunkGap = promauto.With(metrics.Registry).NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    metricPrefix + "inter_chunk_gap_seconds",
			Help:    "Seconds between the successful flushes of consecutive server-sent events carrying non-empty content or text in one streamed response, by model; zero for events sent by the same flush; not time per output token.",
			Buckets: []float64{0.001, 0.005, 0.01, 0.02, 0.03, 0.05, 0.075, 0.1, 0.15, 0.25, 0.5, 1, 2.5, 5},
		},
		[]string{"model"},
	)

	// preProxy observes each step the gateway takes before it hands a request to a backend, by stage.
	//
	// Issue #709: these steps were in no latency series, so a slow policy lookup or Redis decision could not be seen at all.
	// One series per stage rather than one total, because the question it answers is which step was slow.
	// A stage is observed whenever it ran, including when it refused the request, because a slow refusal is still time the client waited.
	// Admission is left out on purpose: admission_wait_seconds already covers it, and a hold there would otherwise be counted twice.
	// There is no tenant label, because the auth stage runs before a tenant is known and a stage's cost is the gateway's, not the tenant's.
	// The buckets start at half a millisecond because the in-memory stages normally finish in microseconds.
	// They run to 60s because the body stage is bounded only by the API server's ReadTimeout (apiReadTimeout in cmd/gateway), and a slow upload past a 5s top bucket fell into +Inf (review of #739).
	preProxy = promauto.With(metrics.Registry).NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    metricPrefix + "pre_proxy_seconds",
			Help:    "Seconds each step before the hand-off to a backend took, by stage: auth, policy, rate_limit, body, request_record, backend_lookup, routing.",
			Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
		},
		[]string{"stage"},
	)

	// rateLimited counts requests rejected by the limiter, by tenant.
	//
	// It overlaps requests{code="429"} by value but exists for a distinct question: which tenant is exceeding its share.
	//
	// With tenant as the only label it feeds an alert rule without summing away model.
	//
	// There is no model label because the limiter runs before the body is parsed (see the ordering in chatCompletions), so the model is not yet known at that point.
	rateLimited = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "rate_limited_total",
			Help: "Total requests rejected by the per-tenant rate limiter.",
		},
		[]string{"tenant"},
	)

	// rateAdmitted counts the tokens the limiter gave, by tenant, at the moment it gave them.
	//
	// requests cannot stand for it: a stream is counted there when it ends, and a request refused before the limiter is counted there too.
	rateAdmitted = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "rate_admitted_total",
			Help: "Total requests the per-tenant rate limiter let through, counted when it did.",
		},
		[]string{"tenant"},
	)

	// An idle gateway has no series of a tenant, and neither has one from before this counter, whose requests nobody counts here.
	// The series without a tenant is there from the start and stays 0, so a reader can tell the two apart while an upgrade replaces the replicas.
	_ = rateAdmitted.WithLabelValues("")

	// redisSeconds is one shared-limiter script call's latency, failures included, because a timeout is the latency an outage adds.
	redisSeconds = promauto.With(metrics.Registry).NewHistogram(
		prometheus.HistogramOpts{
			Name:    metricPrefix + "ratelimit_redis_seconds",
			Help:    "Seconds one shared rate limit call to Redis took, failed calls included.",
			Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25},
		},
	)

	// redisErrors counts failed shared-limiter calls, each of which opens the breaker.
	redisErrors = promauto.With(metrics.Registry).NewCounter(
		prometheus.CounterOpts{
			Name: metricPrefix + "ratelimit_redis_errors_total",
			Help: "Shared rate limit calls to Redis that failed: timeouts, refused connections and script errors.",
		},
	)

	// redisDegraded counts decisions made without Redis, by failure policy; a request held to a request rate and a token rate needs two.
	// Under local each one was judged against a bucket only this replica sees, so the tenant's limit was not the shared one.
	redisDegraded = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "ratelimit_degraded_decisions_total",
			Help: "Rate and token limit decisions made without Redis, by failure policy (local or closed).",
		},
		[]string{"policy"},
	)

	// redisAvailable is 0 while this replica's breaker keeps it off Redis, so an alert does not have to infer it from a rate.
	redisAvailable = promauto.With(metrics.Registry).NewGauge(
		prometheus.GaugeOpts{
			Name: metricPrefix + "ratelimit_redis_available",
			Help: "1 while this replica decides rate limits through Redis, 0 while its breaker keeps it on the failure policy.",
		},
	)

	// tokenDecisions counts the token rate's decisions, so a refusal can be told from an unreachable store.
	tokenDecisions = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "token_limit_decisions_total",
			Help: "Token rate decisions: admitted, exhausted (the tenant's budget is not above zero) or unavailable (the store did not answer).",
		},
		[]string{"tenant", "decision"},
	)

	// tokenCharges counts the requests served under a token rate by what became of their charge.
	// Only charged ones are in the shared budget, so the other two say how far it can be from what was served.
	tokenCharges = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "token_limit_charges_total",
			Help: "Requests served under a token rate: charged, no_count (the engine gave no count) or lost (the shared store did not take the charge).",
		},
		[]string{"tenant", "result"},
	)

	// inflightDecisions counts the tenant in-flight cap's decisions, so a refusal can be told from an unreachable store.
	inflightDecisions = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "inflight_decisions_total",
			Help: "Tenant in-flight cap decisions: admitted, full, recovering (Redis lost its reservations) or unavailable (the store did not answer).",
		},
		[]string{"tenant", "decision"},
	)

	// inflightLeasesLost counts admitted requests ended because their reservation could not be shown held.
	// expired is a holder that could not renew before its deadline; revoked is Redis answering that the reservation is gone.
	inflightLeasesLost = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "inflight_leases_lost_total",
			Help: "Admitted requests ended because their in-flight reservation expired or was revoked.",
		},
		[]string{"reason"},
	)

	// inflightRedisErrors counts failed in-flight store calls by operation.
	// A failed acquire refuses its request; a failed renew is retried; a failed release leaves the slot to expire.
	inflightRedisErrors = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "inflight_redis_errors_total",
			Help: "In-flight store calls to Redis that failed, by operation (acquire, renew, release).",
		},
		[]string{"op"},
	)

	// singleGatewayRefusals counts requests refused because a per-process feature met the shared store.
	singleGatewayRefusals = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "single_gateway_refusals_total",
			Help: "Requests refused with 503 because their backend uses a per-process feature (holdcap, prefix_affinity or pending_prefill) while the gateway runs the shared rate limit store.",
		},
		[]string{"feature"},
	)

	// backendFallbacks counts requests a second backend served after the first failed, and it is separate from
	// upstream_errors_total on purpose: that counter rises on every failed attempt, including the ones a
	// fallback then rescued, so on its own it cannot tell a degraded model from a broken one.
	// The ratio between them is what says whether redundancy is absorbing the failures or merely counting
	// them.
	//
	// "Served" here means a 2xx or 3xx.
	// It used to mean anything below 500, which counted a 401 or a 404 from the spare as redundancy working:
	// the request did reach a second backend, but nothing was rescued, and on a model whose clients are
	// sending bad requests the ratio would report healthy redundancy for a fallback path that has never
	// actually served an answer.
	backendFallbacks = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "backend_fallbacks_total",
			Help: "Requests a later backend answered 2xx or 3xx after an earlier one failed, by tenant and model.",
		},
		[]string{"tenant", "model"},
	)

	// upstreamErrors counts every failed ATTEMPT, including the ones a fallback then rescued, which is what
	// makes it the denominator rather than a duplicate of the counter above.
	upstreamErrors = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "upstream_errors_total",
			Help: "Failed backend ATTEMPTS by tenant and model; a retried request contributes more than one.",
		},
		[]string{"tenant", "model"},
	)

	// backendAttempts counts requests the gateway actually handed to a backend, which is the population every
	// other question about serving has to be asked over.
	//
	// requests_total cannot answer it.
	// Its four record sites all feed the same series, and the label set does not separate them: a 413 or a 429
	// refused at step 7 carries the resolved model name (server.go:485, :488), exactly as a request that was
	// tried and failed does.
	// Deriving the split needs a reader who knows which (code, model-shape) pairs end before step 8 -- and a
	// judgement that lives in the reader rather than in the series is the thing
	// docs/superpowers/specs/2026-09-21-what-a-violation-would-have-to-mean.md exists to refuse.
	//
	// admission_decisions_total does not answer it either.
	// It is recorded at step 7, so everything that ends earlier -- 401, 403, the RPM limiter's 429, a routing
	// failure -- never reaches it, and passing step 7 is not the same as being attempted: the two refusals
	// above sit between it and the first attempt.
	//
	// No threshold is implied by this counter.
	// It says what was tried, not what should have succeeded, and choosing a bar is deliberately left to a
	// stated service objective that does not read any run's results.
	backendAttempts = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "backend_attempts_total",
			Help: "Requests handed to at least one backend, by tenant and model; the denominator for serving outcomes.",
		},
		[]string{"tenant", "model"},
	)

	// admissionDecisions counts every admission-control decision by mode, tenant, model, decision, and reason.
	//
	// Design rationale (design spec Metrics section): decision is "admit" or "reject", and reason is empty on admit and the rejection's machine-readable code (e.g. "input_rate_limit") on reject.
	//
	// Every request records here, admitted or not, and for every mode including "off".
	//
	// Recording only rejections would leave no way to compute an admit rate without also diffing against requests_total, which carries a different set of labels and is not guaranteed to line up 1:1 with admission decisions.
	admissionDecisions = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "admission_decisions_total",
			Help: "Total admission-control decisions by mode, tenant, model, decision, and reason.",
		},
		[]string{"mode", "tenant", "model", "decision", "reason"},
	)

	// admissionInputTokens accumulates each request's estimated input tokens by mode, tenant, and decision.
	//
	// Design rationale (design spec Metrics section, "Decision counts alone cannot prove admission matching; the input-token counter is mandatory."): the static-cap and kv-aware arms are compared by admitted-work fraction (admitted input tokens over offered input tokens), a ratio decision counts cannot express since a decision counts requests, not the token volume each one carries.
	admissionInputTokens = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "admission_input_tokens_total",
			Help: "Total estimated input tokens seen by admission control by mode, tenant, and decision.",
		},
		[]string{"mode", "tenant", "decision"},
	)

	// admissionReservedInputTokens and admissionRunningStandardStreams are the prospective admitter's holds per
	// backend, so a run can show the caps were reached and released rather than assume it.
	admissionReservedInputTokens = promauto.With(metrics.Registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: metricPrefix + "admission_reserved_input_tokens",
			Help: "Standard-tier estimated input tokens the prospective admitter holds and that have not started answering, by backend.",
		},
		[]string{"backend"},
	)
	admissionRunningStandardStreams = promauto.With(metrics.Registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: metricPrefix + "admission_running_standard_streams",
			Help: "Standard-tier requests the prospective admitter holds a stream slot for, by backend.",
		},
		[]string{"backend"},
	)

	// admissionModeActive publishes which admission mode this process resolved --admission-mode to,
	// as a 1 on exactly one mode label.
	//
	// Why a series just for a configuration value.
	//
	// Every other kv-aware series below is a Vec that only acquires a child once the guard has
	// actually observed a backend, so all of them are simply ABSENT when the mode is "off" — and
	// equally absent when the mode is "kv-aware" but the scraper never started or died.
	// Prometheus cannot tell those two apart, which means an alert written over the guard's own
	// gauges goes quiet in exactly the case it exists to catch.
	//
	// This series is set once at startup, before any request or scrape, so it is present whether or
	// not the guard ever reports.
	// It is what lets an alert say "the guard is configured on and is telling us nothing" rather
	// than "the guard is telling us nothing".
	admissionModeActive = promauto.With(metrics.Registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: metricPrefix + "admission_mode_active",
			Help: "The admission mode this gateway process is running, as a 1 on the active mode label.",
		},
		[]string{"mode"},
	)

	// admissionGuardEngaged reports the kv-aware guard's current pressure state per backend: 1
	// while ENGAGED, 0 while RELEASED.
	//
	// Design rationale (design spec Metrics section, arm C): a gauge rather than a counter,
	// since this is a current state, not an accumulating count.
	// It reflects the pressure state machine's internal engaged flag exactly as last
	// published, regardless of telemetry freshness; gpuaas_gateway_backend_telemetry_fresh is
	// the series that tells a reader whether this value (and the two below) are still
	// trustworthy.
	admissionGuardEngaged = promauto.With(metrics.Registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: metricPrefix + "admission_guard_engaged",
			Help: "Whether the kv-aware admission guard is currently ENGAGED (1) or RELEASED (0) for a backend.",
		},
		[]string{"namespace", "backend", "model"},
	)

	// backendKVCacheUsage is the last successfully scraped KV-cache usage fraction for a
	// backend, in [0,1].
	//
	// It holds its last value across a scrape failure rather than resetting to 0, matching
	// "last scraped value" in the design spec's Metrics section; telemetry_fresh is what tells a
	// reader the value may now be stale.
	backendKVCacheUsage = promauto.With(metrics.Registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: metricPrefix + "backend_kv_cache_usage",
			Help: "Last scraped vLLM KV-cache usage fraction for a backend, in [0,1].",
		},
		[]string{"namespace", "backend", "model"},
	)

	// backendWaitingRequests is the last successfully scraped waiting-queue depth for a backend.
	backendWaitingRequests = promauto.With(metrics.Registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: metricPrefix + "backend_waiting_requests",
			Help: "Last scraped vLLM waiting-queue depth for a backend.",
		},
		[]string{"namespace", "backend", "model"},
	)

	// backendTelemetryFresh reports whether a backend's kv-aware telemetry is within
	// maxStaleness of now: 1 fresh, 0 stale (design spec Arm C section, "Expose telemetry
	// freshness").
	//
	// This is the series that distinguishes a genuinely quiet backend (fresh, cacheUsage low)
	// from one the scraper has simply lost contact with (stale, cacheUsage frozen at whatever it
	// last read); admissionGuardEngaged and the two gauges above cannot tell those apart on
	// their own.
	backendTelemetryFresh = promauto.With(metrics.Registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: metricPrefix + "backend_telemetry_fresh",
			Help: "Whether a backend's kv-aware telemetry is fresh (1) or stale (0), i.e. within maxStaleness of the last successful scrape.",
		},
		[]string{"namespace", "backend"},
	)

	// backendScrapeErrors counts failed /metrics scrapes by backend.
	//
	// A rising rate here alongside backendTelemetryFresh dropping to 0 is what operationally
	// distinguishes "the backend is fine but the scrape target/network is broken" from "the
	// backend, and everything talking to it, is just quiet".
	backendScrapeErrors = promauto.With(metrics.Registry).NewCounterVec(
		prometheus.CounterOpts{
			Name: metricPrefix + "backend_scrape_errors_total",
			Help: "Total failed vLLM /metrics scrapes by backend.",
		},
		[]string{"namespace", "backend"},
	)
)

// metricsHTTPHandler exposes the registered series.
//
// HandlerFor is bound to controller-runtime's registry deliberately: the argument-less promhttp.Handler() serves Prometheus's global default registry, where none of the series above are registered.
func metricsHTTPHandler() http.Handler {
	return promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{})
}
