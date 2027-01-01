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

// Command gateway runs the tenant-aware OpenAI-compatible serving gateway.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/tracing"

	"github.com/go-logr/logr"
	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// defaultAdmissionStaticRate and its siblings are static-cap's tuning defaults.
//
// Design rationale (design spec Arm B section, "Tuning procedure"): the real values come from an
// offline simulation against a C pilot's admitted-work fraction and are frozen before the
// confirmatory run, not chosen here.
//
// These defaults exist only so the flag has some starting value; every real run overrides them
// explicitly via --admission-static-rate/--admission-static-burst.
const (
	defaultAdmissionStaticRate    = 2000.0 // tokens/sec
	defaultAdmissionStaticBurst   = 8192   // tokens
	defaultAdmissionLongThreshold = 4096   // tokens; shared by static-cap and kv-aware
)

// defaultAdmissionKV* are kv-aware's tuning defaults.
//
// Design rationale (design spec v1 Mechanism section; v2 Arm C, "Wire mode + flags"): these are
// test/dev starting points only, not tuned numbers.
// W (waiting threshold) in particular is model/hardware/max-num-seqs dependent and calibrated
// from the saturation sweep on the paid GPU pilot; maxStaleness defaults to 3x the scrape
// interval, matching the design spec's own example.
const (
	defaultAdmissionKVEngageUsage    = 0.85
	defaultAdmissionKVReleaseUsage   = 0.75
	defaultAdmissionKVWaitingThresh  = 8 // W; test/dev only, see design spec v1 Mechanism section
	defaultAdmissionKVReleaseSustain = 30 * time.Second
	defaultAdmissionKVScrapeInterval = 2 * time.Second
	defaultAdmissionKVMaxStaleness   = 6 * time.Second // 3x defaultAdmissionKVScrapeInterval
	// A backend under steady traffic is routed to constantly, so this only ever expires one that has stopped
	// receiving requests: it has either been deleted or has nothing to be under pressure about, and both want
	// its scraper stopped and its gauges gone.
	// Far above maxStaleness so a backend cannot be evicted while the guard is still treating its last reading
	// as usable.
	defaultAdmissionKVIdleTimeout = 15 * time.Minute
	// shutdownGrace bounds how long in-flight requests are given after a signal.
	// It sits under the 30s terminationGracePeriodSeconds config/gateway/deployment.yaml sets, so the decision
	// to cut a request belongs to this program rather than to the kubelet's SIGKILL; a test pins the two.
	shutdownGrace = 25 * time.Second
	// exitBudget is the one deadline every step after the drain shares, such as flushing traces.
	// One deadline rather than a timeout per step, because per-step timeouts add up: a 5s trace flush after a multi-second usage drain ran past the pod's grace (review of #741).
	// It fits in the 5s between shutdownGrace and the pod's 30s terminationGracePeriodSeconds with half a second left for the process to exit; a test pins it.
	exitBudget                      = 4500 * time.Millisecond
	defaultAdmissionKVScrapeTimeout = 1 * time.Second
	// apiReadHeaderTimeout ends a connection whose request line and headers have not arrived, so a client that
	// opens connections and trickles bytes cannot hold goroutines and file descriptors without ever sending a request.
	apiReadHeaderTimeout = 10 * time.Second
	// apiReadTimeout bounds reading the whole request, headers and body, so a 1 MiB body must arrive at about
	// 17 KiB/s; a body still arriving is answered 408 rather than held open.
	// It does not bound the response: a stream that outlives it is not cut, and a test pins that.
	apiReadTimeout = 60 * time.Second
	// usageQueue is how many usage records may wait for the ledger's writer.
	// At 42 req/s, the highest rate hack/a10g-gateway-kind.sh replays, it holds about six minutes of a stalled disk.
	// Past that a record is dropped and counted lost rather than holding the request.
	usageQueue = 16384
	// usagePruneEvery is how often records past the retention are deleted.
	usagePruneEvery = time.Hour
	// defaultUsageSpoolMaxBytes bounds the spool's segments together.
	// A typical record frame is 432 bytes, so this holds about 620,000 records, about 21 hours at 8 req/s with the
	// writer stopped, and a volume sized for 30 days of ledger at that rate has room for it many times over.
	defaultUsageSpoolMaxBytes = 256 << 20
	// defaultUsageSpoolFsyncInterval is how much a node crash can take from the spool.
	// It keeps the fsync off the request path; a process that dies keeps every frame regardless, through the page cache.
	defaultUsageSpoolFsyncInterval = time.Second
)

// newAPIServer is the OpenAI-compatible API server with its read limits.
//
// It had none: no header, read or idle timeout, so a client that never finished its request held a goroutine and
// a connection for as long as it liked, before any admission or rate limit could see it.
// No write timeout is set, because a write timeout would cut every streamed generation longer than it.
func newAPIServer(addr string, h http.Handler, readHeader, read time.Duration) *http.Server {
	return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: readHeader, ReadTimeout: read}
}

// newMetricsServer is the server for metrics, the usage routes and the probes, with the API server's read limits.
//
// It had none after the API server got its own, so a peer that reached the port and never finished a request held a
// goroutine and a file descriptor for as long as it liked.
// The two listeners share one process and one descriptor limit, and the kubelet probes this one.
// Every request here is a GET without a body, so the limits that fit a 1 MiB completion request fit these too.
// No write timeout is set here either, because a page of usage records is as long as its reader is slow.
func newMetricsServer(addr string, h http.Handler, readHeader, read time.Duration) *http.Server {
	return newAPIServer(addr, h, readHeader, read)
}

// newScheme registers the core and platform types the gateway reads.
func newScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("client-go scheme: %w", err)
	}
	if err := platformv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("platform scheme: %w", err)
	}
	return scheme, nil
}

func main() {
	// Development mode stays the default, as it is for the operator, and --zap-devel=false selects JSON at info level.
	// The logger is set after the flags are parsed; ctrl.Log hands what is logged before then to it once it is.
	zapOpts := zap.Options{Development: true}
	log := ctrl.Log.WithName("gateway")
	ctx := ctrl.SetupSignalHandler()

	var (
		admissionModeFlag    string
		admissionStaticRate  float64
		admissionStaticBurst int
		// The prospective mode's two caps have no default: they are a registration's choice, not this binary's.
		admissionProspectivePrefill int
		admissionProspectiveStreams int
		admissionSerialMaxHold      time.Duration
		admissionFixedSpacing       time.Duration
		admissionFixedMaxHold       time.Duration
		admissionLongThreshold      int
		// admissionReportBackendState is the benchmark-only switch; see the flag description.
		admissionReportBackendState bool
		// enforceBenchmarkProfile is the other benchmark-only switch, and it refuses traffic rather than
		// annotating it, so it stays off unless a run asks for it.
		enforceBenchmarkProfile bool
		// bindPriority reorders traffic on a priority-scheduling engine, so it too stays off unless asked for.
		bindPriority bool
		// trustClientTraceContext lets a caller's traceparent parent the gateway's span; the header arrives before authentication, so it stays off unless every caller is trusted.
		trustClientTraceContext bool
		// requestRecordPath is empty by default, and an empty path records nothing.
		requestRecordPath string
		// requestLog writes three lines a request, so it is off unless something collects them.
		requestLog bool
		// diagnosticsRequests is 0 by default, and 0 keeps nothing to read back.
		diagnosticsRequests int
		// usageLedgerPath is empty by default, and an empty path keeps no usage ledger.
		usageLedgerPath string
		// usagePricesPath is optional: without it tokens are recorded and their cost is reported as unknown.
		usagePricesPath string
		// usageBearerTokenFile is the token /usage demands; without it /usage demands the metrics token.
		usageBearerTokenFile string
		// usageRetention is how long usage records are kept; 0 keeps them for as long as the volume lasts.
		usageRetention time.Duration
		// usageSpoolDir is empty by default, and an empty path keeps the queue in memory as before.
		usageSpoolDir string
		// usageSpoolMaxBytes bounds the spool; a record past it is counted lost.
		usageSpoolMaxBytes int64
		// usageSpoolFsyncInterval is how often the spool is fsynced; 0 fsyncs each record on the request path.
		usageSpoolFsyncInterval time.Duration
		// usageOTLPEndpoint is empty by default, and empty makes no connection, exporter or meter provider.
		usageOTLPEndpoint string
		// usageOTLPCAFile is empty by default, and empty verifies an https collector against the system roots.
		usageOTLPCAFile string
		// metricsBearerTokenFile is empty by default so a deployment that sets nothing keeps an open /metrics.
		metricsBearerTokenFile string
		// shutdownLinger is 0 by default, because a single replica has no other Pod for a closed connection to move to.
		shutdownLinger time.Duration
		// endpointPickerCAFile is empty by default, because the pickers rendered today sign their own certificates.
		endpointPickerCAFile string
		// engineTLSDir is empty by default, and empty refuses every request to an engine that requires mutual TLS.
		engineTLSDir        string
		retireLeftEndpoints bool

		admissionKVEngageUsage    float64
		admissionKVReleaseUsage   float64
		admissionKVWaitingThresh  int
		admissionKVReleaseSustain time.Duration
		admissionKVScrapeInterval time.Duration
		admissionKVMaxStaleness   time.Duration
		admissionKVScrapeTimeout  time.Duration
		admissionKVIdleTimeout    time.Duration

		// holdLimits bounds what serial-prefill, HoldCap and fixed-spacing keep while requests wait; on by default.
		holdLimits = gateway.DefaultHoldLimits

		// rateLimit selects where tenants' buckets live; memory, the default, is the store this gateway always had.
		rateLimit rateLimitFlags
		// inflight is the tenant in-flight cap, kept on whichever store rateLimit selects; empty caps nobody.
		inflight inflightFlags
		// replica bounds what this one process holds, whatever the store; zero, the default, bounds nothing.
		// Off by default because no run has yet shown which number stops the restart of issue #1154 or what it costs.
		replica gateway.ReplicaLimits
	)
	flag.IntVar(&replica.Requests, "replica-max-requests", 0,
		"the most completion requests this replica holds at once, counted from the moment a request arrives and before its "+
			"body is read; above it a request is answered 503 replica_full with Retry-After. 0, the default, sets no bound. "+
			"The count is this process's own, so each replica has its own bound on either --rate-limit-store.")
	flag.IntVar(&replica.TenantRequests, "replica-tenant-max-requests", 0,
		"the most of --replica-max-requests one tenant may hold, so a tenant uploading slowly or streaming for long cannot "+
			"take every slot; above it the tenant is answered 503 replica_tenant_full. 0, the default, lets one tenant fill "+
			"the replica. --tenant-max-inflight does not do this: it is taken after the body is read.")
	flag.StringVar(&inflight.caps, "tenant-max-inflight", "",
		"the most requests a tenant may have being served at once, as tenant=N pairs separated by commas, with *=N for every "+
			"tenant not named; empty, the default, caps nobody. A GPUQuotaPolicy's maxOpenRequests caps its tenant as well, and the "+
			"smaller of the two holds. Kept on the --rate-limit-store: memory counts in this process, "+
			"redis keeps leased reservations every replica shares and needs --rate-limit-redis-failure-policy=closed, because it "+
			"has no local fallback.")
	flag.DurationVar(&inflight.leaseTTL, "tenant-inflight-lease-ttl", gateway.DefaultInflightLeaseTTL,
		"redis store: how long an in-flight reservation outlives its holder's last renewal, which bounds how long a dead "+
			"replica's reservations keep their slots and how long a Redis that lost its data refuses requests.")
	flag.StringVar(&inflight.keyPrefix, "tenant-inflight-redis-key-prefix", gateway.DefaultInflightKeyPrefix,
		"redis store: prefix of every in-flight key. Must differ from every other deployment's on the same Redis, and must be "+
			"set whenever --rate-limit-redis-key-prefix is. The Redis must run with no persistence and maxmemory-policy "+
			"noeviction, which the gateway checks at start.")
	flag.StringVar(&rateLimit.store, "rate-limit-store", rateLimitStoreMemory,
		"where each tenant's token bucket lives: memory (this process; run one replica) or redis (shared by every replica). "+
			"redis refuses --admission-mode other than off, and answers 503 for HoldCap and PrefixAffinity backends, "+
			"because those keep their state in one process.")
	flag.StringVar(&rateLimit.redis.Addr, "rate-limit-redis-addr", "",
		"redis store: host:port of the Redis every replica shares. Required with --rate-limit-store=redis.")
	flag.StringVar(&rateLimit.passwordFile, "rate-limit-redis-password-file", "",
		"redis store: file holding the Redis password; empty sends none. A named file that is missing or empty stops the gateway.")
	flag.BoolVar(&rateLimit.tls, "rate-limit-redis-tls", false,
		"redis store: connect with TLS and verify the server's certificate against its host name. The tenant in-flight cap uses the same connection settings.")
	flag.StringVar(&rateLimit.caFile, "rate-limit-redis-ca-file", "",
		"redis store: PEM file of the CAs that may sign the Redis certificate; empty uses the system's. Needs --rate-limit-redis-tls.")
	flag.StringVar(&rateLimit.redis.KeyPrefix, "rate-limit-redis-key-prefix", gateway.DefaultRedisKeyPrefix,
		"redis store: prefix of every tenant's request bucket; the tenant name follows it. Must end in a colon. Token budgets "+
			"are kept under the same prefix with .tokens before that colon, so no other prefix on this Redis may begin with either.")
	flag.DurationVar(&rateLimit.redis.Timeout, "rate-limit-redis-timeout", gateway.DefaultRedisTimeout,
		"redis store: bound on one call, dial included; a call past it is a Redis failure.")
	flag.StringVar((*string)(&rateLimit.redis.FailurePolicy), "rate-limit-redis-failure-policy", string(gateway.RedisFailureLocal),
		"redis store: what a request gets while Redis cannot answer: local (this replica's own bucket, up to N times the limit "+
			"across N replicas) or closed (503 rate_limit_unavailable).")
	flag.StringVar(&admissionModeFlag, "admission-mode", string(gateway.AdmissionOff),
		"Admission control mode on the inference path: off, static-cap, kv-aware, prospective, serial-prefill, or fixed-spacing.")
	flag.IntVar(&admissionProspectivePrefill, "admission-prospective-prefill-tokens", 0,
		"prospective mode: per-backend cap on standard-tier input tokens reserved and not yet answering. Required.")
	flag.IntVar(&admissionProspectiveStreams, "admission-prospective-streams", 0,
		"prospective mode: per-backend cap on running standard-tier requests. Required.")
	flag.DurationVar(&admissionSerialMaxHold, "admission-serial-prefill-max-hold", 0,
		"serial-prefill mode: the longest a standard request is held for its turn before it is refused. Required.")
	flag.DurationVar(&admissionFixedSpacing, "admission-fixed-spacing", 0,
		"fixed-spacing mode: the least time between two standard admissions on a backend. Required.")
	flag.DurationVar(&admissionFixedMaxHold, "admission-fixed-spacing-max-hold", 0,
		"fixed-spacing mode: the longest a standard request is held for its turn before it is refused. Required.")
	flag.Int64Var(&holdLimits.Requests, "admission-hold-max-requests", holdLimits.Requests,
		"the most standard requests the gateway holds for their turn at once, across serial-prefill, HoldCap and fixed-spacing; one past it is refused with 503 hold_full.")
	flag.Int64Var(&holdLimits.Bytes, "admission-hold-max-bytes", holdLimits.Bytes,
		"the most request body bytes the held requests may keep at once; one past it is refused with 503 hold_full.")
	flag.Int64Var(&holdLimits.TenantRequests, "admission-hold-tenant-max-requests", holdLimits.TenantRequests,
		"the most held requests one tenant may have at once; one past it is refused with 503 hold_tenant_full.")
	flag.Int64Var(&holdLimits.TenantBytes, "admission-hold-tenant-max-bytes", holdLimits.TenantBytes,
		"the most held body bytes one tenant may have at once; one past it is refused with 503 hold_tenant_full.")
	flag.Float64Var(&admissionStaticRate, "admission-static-rate", defaultAdmissionStaticRate,
		"static-cap mode: sustained per-backend input-token refill rate, in tokens/sec.")
	flag.IntVar(&admissionStaticBurst, "admission-static-burst", defaultAdmissionStaticBurst,
		"static-cap mode: per-backend input-token bucket burst capacity, in tokens.")
	flag.BoolVar(&enforceBenchmarkProfile, "enforce-benchmark-profile", false,
		"refuse a request body outside the M5-b experiment's registered text-only shape with 422 profile_violation. "+
			"Benchmark runs only: it rejects tools, functions, a top-level system, priority, multimodal content and "+
			"any unknown field, none of which the input estimate counts, so a run that accepted them would report an "+
			"admitted-work fraction over a population it never measured.")
	flag.BoolVar(&bindPriority, "bind-priority", false,
		"write the tenant tier's engine priority into every forwarded request (premium 0, standard 1), overwriting "+
			"any priority the caller sent. Only meaningful for an engine started with --scheduling-policy=priority.")
	flag.BoolVar(&trustClientTraceContext, "trust-client-trace-context", false,
		"make a caller's W3C traceparent the parent of the gateway's request span and pass it to the engine. Off by default: "+
			"the header arrives before authentication, so an untrusted caller's request starts a new trace linked to its own, "+
			"and its traceparent, tracestate and baggage are dropped before the engine. Turn it on only behind a proxy or mesh that sets the header itself.")
	flag.BoolVar(&requestLog, "request-log", false,
		"write one JSON line to stderr when a request is accepted, handed to a backend and finished, with its request, entry and trace IDs "+
			"and tenant and none of its content; config/incident-logs collects them.")
	flag.StringVar(&requestRecordPath, "request-record-path", "",
		"append the gateway's per-request record (arrival, decision, forward, release, first content) to this file "+
			"as JSON lines. For the benchmark only: each arrival is synced to disk before admission, which costs "+
			"latency an ordinary deployment has no reason to pay.")
	flag.IntVar(&diagnosticsRequests, "diagnostics-requests", 0,
		"keep the last N finished requests (routing decision, admission wait, gateway first content, trace id) readable by "+
			"their own tenant at GET "+gateway.DiagnosticsPath+"{request id or body gpuaas_correlation_id} on the user port. 0, the default, keeps none.")
	flag.StringVar(&usageLedgerPath, "usage-ledger-path", "",
		"keep the per-tenant usage ledger (tokens served per request, from the engine's usage) in this SQLite file, "+
			"and serve its hourly aggregate at /usage on the metrics port. Per-tenant usage metering, not a billing "+
			"record: a record can be lost, and platformctl usage invoice says what its figures do not cover. "+
			"Streaming requests are always asked for the engine's usage chunk, and a caller that did not ask for it "+
			"does not receive it. Needs --usage-bearer-token-file or --metrics-bearer-token-file.")
	flag.StringVar(&usageBearerTokenFile, "usage-bearer-token-file", "",
		"file holding the bearer token /usage demands. Without it /usage demands the metrics token, and with neither "+
			"the gateway refuses to start with --usage-ledger-path, because the report names every tenant.")
	flag.DurationVar(&usageRetention, "usage-retention", 30*24*time.Hour,
		"delete usage records that ended longer ago than this, checked hourly; 0 keeps every record. The ledger "+
			"records how far it was pruned, and platformctl usage invoice refuses a period that starts before that.")
	flag.StringVar(&usageSpoolDir, "usage-spool-dir", "",
		"keep the usage ledger's write queue in append-only files in this directory instead of memory, so records "+
			"queued when the process dies are written by the next start. Needs --usage-ledger-path; put it on the same "+
			"volume, and give each gateway process its own directory. Empty keeps the in-memory queue.")
	flag.Int64Var(&usageSpoolMaxBytes, "usage-spool-max-bytes", defaultUsageSpoolMaxBytes,
		"bound on the usage spool's files together; a record that does not fit is counted in "+
			"gpuaas_gateway_usage_records_lost_total")
	flag.DurationVar(&usageSpoolFsyncInterval, "usage-spool-fsync-interval", defaultUsageSpoolFsyncInterval,
		"fsync the usage spool this often, which bounds what a node crash can take; a killed process loses nothing it "+
			"spooled either way. 0 fsyncs every record before its response ends.")
	flag.StringVar(&usageOTLPEndpoint, "usage-otlp-endpoint", "",
		"export the usage ledger's request and token counts as OpenTelemetry metrics over OTLP/gRPC to this collector, "+
			"given as http://HOST:PORT (plain text) or https://HOST:PORT (TLS). They count the rows the ledger inserted. "+
			"Needs --usage-ledger-path. The OTEL_EXPORTER_OTLP_* variables do not apply to it. Empty, the default, "+
			"exports nothing.")
	flag.StringVar(&usageOTLPCAFile, "usage-otlp-ca-file", "",
		"PEM file of the certificates an https --usage-otlp-endpoint is verified against, in place of the system roots")
	flag.StringVar(&usagePricesPath, "usage-prices-path", "",
		"JSON price table per model, per 1M input and output tokens, each with its source; used with "+
			"--usage-ledger-path to report cost. Models it does not name are reported unpriced.")
	flag.BoolVar(&admissionReportBackendState, "admission-report-backend-state", false,
		"report the pressure reading each admission decision was made from, on the response. "+
			"For the benchmark only: a caller has no business knowing how full the engine's KV cache is.")
	flag.IntVar(&admissionLongThreshold, "admission-long-threshold", defaultAdmissionLongThreshold,
		"static-cap and kv-aware modes: minimum estimated input tokens for a standard-tier "+
			"request to enter the eligible population.")
	flag.Float64Var(&admissionKVEngageUsage, "admission-kv-engage-usage", defaultAdmissionKVEngageUsage,
		"kv-aware mode: KV-cache usage fraction above which a backend engages. Test/dev "+
			"default; real value is tuned on the paid GPU pilot.")
	flag.Float64Var(&admissionKVReleaseUsage, "admission-kv-release-usage", defaultAdmissionKVReleaseUsage,
		"kv-aware mode: KV-cache usage fraction below which a backend may release. Test/dev "+
			"default; real value is tuned on the paid GPU pilot.")
	flag.IntVar(&admissionKVWaitingThresh, "admission-kv-waiting-threshold", defaultAdmissionKVWaitingThresh,
		"kv-aware mode: waiting-queue depth (W) above which a backend engages. "+
			"Model/hardware/max-num-seqs dependent; test/dev default only, real value comes "+
			"from the saturation sweep.")
	flag.DurationVar(&admissionKVReleaseSustain, "admission-kv-release-sustain", defaultAdmissionKVReleaseSustain,
		"kv-aware mode: how long usage and waiting must stay under the release thresholds "+
			"before a backend releases.")
	flag.DurationVar(&admissionKVScrapeInterval, "admission-kv-scrape-interval", defaultAdmissionKVScrapeInterval,
		"kv-aware mode: how often each registered backend's /metrics endpoint is scraped.")
	flag.DurationVar(&admissionKVMaxStaleness, "admission-kv-max-staleness", defaultAdmissionKVMaxStaleness,
		"kv-aware mode: how long since the last successful scrape before the guard bypasses "+
			"(admits) rather than acting on stale telemetry.")
	flag.DurationVar(&admissionKVIdleTimeout, "admission-kv-idle-timeout", defaultAdmissionKVIdleTimeout,
		"how long a backend may go unrouted before its scraper is stopped and its gauges removed; "+
			"must be well above --admission-kv-scrape-interval")
	flag.DurationVar(&admissionKVScrapeTimeout, "admission-kv-scrape-timeout", defaultAdmissionKVScrapeTimeout,
		"kv-aware mode: HTTP timeout for a single /metrics scrape.")
	flag.StringVar(&endpointPickerCAFile, "endpoint-picker-ca-file", "",
		"PEM file of the CA that signs the endpoint pickers' certificates, each for the name <picker>.<namespace>.svc. "+
			"Empty accepts any certificate, which is all the pickers the operator renders today can offer: they sign their own.")
	flag.StringVar(&engineTLSDir, "engine-tls-dir", "",
		"directory with tls.crt, tls.key and ca.crt, the client certificate for engines whose InferenceDeployment sets engineTransport MTLS "+
			"(config/gateway-engine-mtls mounts it). Read again as it is renewed. Empty answers requests to such engines 503 engine_tls_not_configured.")
	flag.BoolVar(&retireLeftEndpoints, "retire-left-endpoints", false,
		"open new connections once an engine has left its Service, because an open one stays with it and steady traffic never lets it end. "+
			"It covers engines without mutual TLS. Off keeps every pooled connection until it has been idle for 4s.")
	flag.StringVar(&metricsBearerTokenFile, "metrics-bearer-token-file", "",
		"path to a file holding the bearer token /metrics on :8081 requires. "+
			"Empty leaves /metrics open; /readyz stays open either way because the kubelet probes it without credentials.")
	flag.DurationVar(&shutdownLinger, "shutdown-linger", 0,
		"after a stop signal, keep answering on open connections for up to this long, each response asking its "+
			"client to close the connection, before the drain closes the connections still idle; "+
			"0 starts the drain at the signal. The Pod's terminationGracePeriodSeconds must cover it as well.")
	// The routing sizes default to what the prefix-aware routing study registered, so a gateway started with no
	// flags, as Argo starts it, runs the registered treatment; they matter only to backends that name a policy.
	routing := gateway.DefaultRoutingConfig()
	flag.IntVar(&routing.ChunkChars, "routing-prefix-chunk-chars", routing.ChunkChars,
		"PrefixAffinity: characters per hashed prompt chunk.")
	flag.IntVar(&routing.CapacityChunks, "routing-prefix-capacity-chunks", routing.CapacityChunks,
		"PrefixAffinity: chunks the index remembers per backend, sized to the engine's KV capacity.")
	flag.IntVar(&routing.MaxBackends, "routing-prefix-max-backends", routing.MaxBackends,
		"PrefixAffinity: backends the index remembers; with the capacity, the bound on its memory.")
	flag.IntVar(&routing.MaxChunks, "routing-prefix-max-chunks", routing.MaxChunks,
		"PrefixAffinity: chunks hashed per request at most.")
	flag.IntVar(&routing.StepBudgetTokens, "routing-step-budget-tokens", routing.StepBudgetTokens,
		"PrefixAffinity: the engine's per-step token budget the load escape divides a match by.")
	resends := gateway.DefaultResendConfig()
	flag.DurationVar(&resends.After, "resend-unanswered-after", resends.After,
		"send a request once more, to another InferenceDeployment of its model, when its engine gave no byte of an answer: a stream after this "+
			"long, any request after a lost connection or the 30s header timeout. The first attempt is closed before the second is opened. "+
			"Set it above the healthy first-token p99, and only where engines run no tools of their own. 0, the default, sends nothing again.")
	flag.Float64Var(&resends.Share, "resend-share", resends.Share,
		"the most of a model's requests that may be sent again, as a fraction in whole thousandths from 0.001 to 1, so that an outage cannot double the load.")
	flag.IntVar(&resends.Burst, "resend-burst", resends.Burst,
		"how many of a model's requests may be sent again at once on top of --resend-share.")
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))

	scheme, err := newScheme()
	if err != nil {
		log.Error(err, "register the types the gateway reads")
		os.Exit(1)
	}

	// Resolve the flag to an Admitter before touching the cache or apiserver, so a bad flag fails
	// fast rather than after the gateway has already started reading Kubernetes.
	admissionMode := gateway.AdmissionMode(admissionModeFlag)
	// Before the admitter, whose scrapes reach the engines too.
	engineTLS, err := gateway.OpenEngineTLS(engineTLSDir)
	if err != nil {
		log.Error(err, "engine certificates", "dir", engineTLSDir)
		os.Exit(1)
	}
	admitter, stopAdmitter, err := newAdmitter(admissionMode, admitterFlags{
		staticRate:         admissionStaticRate,
		staticBurst:        admissionStaticBurst,
		longThreshold:      admissionLongThreshold,
		prospectivePrefill: admissionProspectivePrefill,
		prospectiveStreams: admissionProspectiveStreams,
		serialMaxHold:      admissionSerialMaxHold,
		fixedSpacing:       admissionFixedSpacing,
		fixedMaxHold:       admissionFixedMaxHold,
		kv: gateway.KVAwareConfig{
			EngageUsage:    admissionKVEngageUsage,
			ReleaseUsage:   admissionKVReleaseUsage,
			WaitingThresh:  admissionKVWaitingThresh,
			ReleaseSustain: admissionKVReleaseSustain,
			ScrapeInterval: admissionKVScrapeInterval,
			MaxStaleness:   admissionKVMaxStaleness,
			IdleTimeout:    admissionKVIdleTimeout,
			HTTPTimeout:    admissionKVScrapeTimeout,
			LongThreshold:  admissionLongThreshold,
			EngineTLS:      engineTLS,
		},
	})
	if err != nil {
		log.Error(err, "configure admission control", "mode", admissionModeFlag)
		os.Exit(1)
	}
	// stopAdmitter is called by the shutdown sequence below rather than from a goroutine of its own here.
	//
	// Two goroutines both waking on ctx.Done() raced, and the losing order was the likely one: the scrapers
	// stopped while requests were still draining, so every completion still in flight was admitted by a guard
	// that had lost its telemetry and failed open.
	// Shutdown is one sequence — stop accepting, drain, then stop the machinery the drained requests were
	// using.

	cfg := ctrl.GetConfigOrDie()
	// Settle the namespace before building the cache.
	//
	// It is hoisted here because NewCache needs it to confine the Secret watch.
	//
	// Server.Namespace needs the same value below.
	//
	// Were the two to disagree, the gateway would watch one namespace and look for the Secret in another.
	//
	// Every request would fall to 401.
	//
	// Deriving both from one variable makes that mismatch impossible.
	namespace := envOr("GATEWAY_NAMESPACE", "default")
	// The Secret's name is settled here for the same reason: the cache watches that one Secret and nothing else.
	apiKeySecret := envOr("GATEWAY_API_KEY_SECRET", "gateway-api-keys")
	ca, cl, err := gateway.NewCache(ctx, cfg, scheme, namespace, apiKeySecret)
	if err != nil {
		log.Error(err, "build cache")
		os.Exit(1)
	}

	live, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		log.Error(err, "build the client that reads past the cache")
		os.Exit(1)
	}

	s := &gateway.Server{
		Client:                  cl,
		LiveSlices:              live,
		Namespace:               namespace,
		APIKeySecret:            apiKeySecret,
		TrustClientTraceContext: trustClientTraceContext,
	}
	s.UseEngineTLS(engineTLS)
	if retireLeftEndpoints {
		if err := s.RetireLeftEndpoints(ctx, ca); err != nil {
			log.Error(err, "retire connections to engines that left")
			os.Exit(1)
		}
	}
	if err := errors.Join(s.SetRoutingConfig(routing), s.ResendUnanswered(resends)); err != nil {
		log.Error(err, "configure routing and resends")
		os.Exit(1)
	}
	// The token is loaded before anything listens, so a missing or empty file stops the process rather than leaving an open /metrics behind a flag that claims otherwise.
	if metricsBearerTokenFile != "" {
		if err := s.RequireMetricsBearerTokenFile(metricsBearerTokenFile); err != nil {
			log.Error(err, "metrics authentication")
			os.Exit(1)
		}
	}
	if endpointPickerCAFile != "" {
		if err := s.VerifyEndpointPickers(endpointPickerCAFile); err != nil {
			log.Error(err, "endpoint picker certificates")
			os.Exit(1)
		}
	}
	// Turn on the per-tenant token bucket registry.
	//
	// It happens here rather than in the struct literal because bucketRegistry is unexported to the gateway package.
	//
	// The package exposes one method and main merely states the intent to rate limit.
	//
	// Skipping this call would leave buckets nil while serving, so the gateway guards that case.
	closeRateLimiter, err := installRateLimiter(s, rateLimit, admissionMode)
	if err != nil {
		log.Error(err, "configure the rate limit store", "store", rateLimit.store)
		os.Exit(1)
	}
	// Closed after serve returns, because the drain still admits requests through it.
	defer func() {
		if err := closeRateLimiter(); err != nil {
			log.Error(err, "close the rate limit store")
		}
	}()
	closeInflight, err := installHeldLimits(s, replica, rateLimit, inflight)
	if err != nil {
		log.Error(err, "configure the replica bound and the tenant in-flight cap", "store", rateLimit.store)
		os.Exit(1)
	}
	// Closed after serve returns for the same reason: a draining request still renews and releases its reservation.
	defer func() {
		if err := closeInflight(); err != nil {
			log.Error(err, "close the in-flight store")
		}
	}()
	// Install the admission-control implementation resolved from --admission-mode above.
	//
	// Why here rather than in the struct literal: SetAdmitter is exported for the same reason
	// InitRateLimiter is (admitter is unexported to the gateway package), and mode travels with it
	// so the metrics label can never disagree with which Admitter is actually running.
	s.SetAdmitter(admissionMode, admitter)
	// Refused at start rather than clamped, so a deployment never runs with limits other than the ones it wrote.
	if err := s.SetHoldLimits(holdLimits); err != nil {
		log.Error(err, "configure the hold limits")
		os.Exit(1)
	}
	// A backend can choose its own admission, so the process-wide mode above no longer says what every request gets.
	// A release reads its evidence from the step counts, so a gateway that cannot report them does not start either.
	if err := errors.Join(s.RegisterBackendAdmissionMetric(), s.RegisterReleaseStepMetric()); err != nil {
		log.Error(err, "register the backend admission gauge and the release step counts")
		os.Exit(1)
	}
	s.ReportBackendState(admissionReportBackendState)
	s.EnforceBenchmarkProfile(enforceBenchmarkProfile)
	s.BindPriority(bindPriority)
	var requestLogExit []exitStep
	if requestLog {
		requestLogExit = []exitStep{{name: "end the request log", run: s.LogRequests(os.Stderr)}}
	}
	if requestRecordPath != "" {
		rec, err := gateway.OpenRequestRecorder(requestRecordPath)
		if err != nil {
			log.Error(err, "cannot open the request record")
			os.Exit(1)
		}
		// Closed on exit so the last done lines reach the file; the arrive lines are already synced.
		defer func() { _ = rec.Close() }()
		s.RecordRequests(rec)
	}
	if err := s.EnableDiagnostics(diagnosticsRequests); err != nil {
		log.Error(err, "invalid --diagnostics-requests")
		os.Exit(1)
	}
	usageExit, err := startUsageLedger(logr.NewContext(ctx, log), s, usageFlags{ledgerPath: usageLedgerPath,
		pricesPath: usagePricesPath, tokenFile: usageBearerTokenFile, retention: usageRetention,
		spoolDir: usageSpoolDir, spoolMaxBytes: usageSpoolMaxBytes, spoolFsyncInterval: usageSpoolFsyncInterval,
		otlpEndpoint: usageOTLPEndpoint, otlpCAFile: usageOTLPCAFile})
	if err != nil {
		log.Error(err, "usage ledger")
		os.Exit(1)
	}

	// Start the cache and flip readiness once it has synced.
	go func() {
		if err := ca.Start(ctx); err != nil {
			log.Error(err, "cache stopped")
		}
	}()
	go func() {
		if ca.WaitForCacheSync(ctx) {
			s.MarkReady()
			log.Info("cache synced; gateway ready")
		}
	}()

	// Serve metrics/readiness on :8081 and the OpenAI-compatible API on :8080.
	//
	// Both are named servers rather than http.ListenAndServe, so both can be shut down.
	//
	// A signal previously ended the process while requests were mid-flight: SetupSignalHandler cancelled ctx,
	// which stopped the cache and the scrapers, and nothing at all told the HTTP servers.
	// Kubernetes sends SIGTERM and then waits out terminationGracePeriodSeconds, so every completion in flight
	// — some of them streaming for minutes — was cut at whatever byte it had reached, and the client saw a
	// truncated response rather than a refused one.
	// On a gateway whose whole job is proxying long generations that is the failure mode most worth having.
	// Off unless OTEL_EXPORTER_OTLP_ENDPOINT or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is set (issue #717).
	// Installed before the server starts, so the first request already has a tracer to report to.
	var api, metrics *http.Server
	shutdownTracing, apiLn, metricsLn, err := startListening(logr.NewContext(ctx, log), usageExit,
		func() (func(context.Context) error, error) { return tracing.Setup(ctx, "gpuaas-gateway", os.Getenv) },
		func() (net.Listener, net.Listener, error) {
			api = newAPIServer(":8080", s.Handler(), apiReadHeaderTimeout, apiReadTimeout)
			metrics = newMetricsServer(":8081", s.MetricsHandler(), apiReadHeaderTimeout, apiReadTimeout)
			apiLn, err := net.Listen("tcp", api.Addr)
			if err != nil {
				return nil, nil, fmt.Errorf("listen on %s: %w", api.Addr, err)
			}
			metricsLn, err := net.Listen("tcp", metrics.Addr)
			if err != nil {
				_ = apiLn.Close()
				return nil, nil, fmt.Errorf("listen on %s: %w", metrics.Addr, err)
			}
			return apiLn, metricsLn, nil
		})
	if err != nil {
		log.Error(err, "gateway did not start")
		os.Exit(1)
	}
	log.Info("serving", "addr", api.Addr)
	serveErr := serve(logr.NewContext(ctx, log), api, apiLn, metrics, metricsLn, shutdownGrace, shutdownLinger, stopAdmitter)
	// A fresh context, because ctx is already cancelled by the signal that started the drain.
	exitCtx, cancel := context.WithTimeout(logr.NewContext(context.Background(), log), exitBudget)
	// Traces are flushed after the drain, so the spans of requests that finished during it are exported too.
	// The usage ledger's steps come ahead of the trace flush: what a tenant consumed is a record, a trace is diagnosis, and the record gets the budget first.
	// The request log ends last, so requests the drain cut have had the longest time to write their last lines.
	runExitSteps(exitCtx, append(append(usageExit, exitStep{name: "flush traces", run: shutdownTracing}), requestLogExit...)...)
	cancel()
	if serveErr != nil {
		log.Error(serveErr, "serving stopped")
		os.Exit(1)
	}
	log.Info("stopped serving")
}

// startListening sets up tracing and opens the listeners, the startup steps that can still fail after the usage
// ledger has started.
//
// A failure here runs the ledger's exit steps, under exit's budget, before returning.
// A spooled recorder starts writing what the previous process left as soon as it is made, so by now rows may be in
// the ledger that only this process's meter has counted.
// Exiting without the steps would lose that count from the OTLP export for good, because the next start finds those
// entries already written and inserts, and counts, nothing.
// Running the steps was chosen over starting the ledger after the listeners, because the metrics handler mounts
// /usage only when it is built with the ledger already in place.
func startListening(ctx context.Context, usageExit []exitStep,
	setupTracing func() (func(context.Context) error, error),
	listen func() (net.Listener, net.Listener, error)) (func(context.Context) error, net.Listener, net.Listener, error) {
	abort := func(err error, steps ...exitStep) (func(context.Context) error, net.Listener, net.Listener, error) {
		// A fresh context, because the failure may have come from ctx itself being done.
		exitCtx, cancel := context.WithTimeout(logr.NewContext(context.Background(), logr.FromContextOrDiscard(ctx)),
			exitBudget)
		defer cancel()
		runExitSteps(exitCtx, append(slices.Clone(usageExit), steps...)...)
		return nil, nil, nil, err
	}
	shutdownTracing, err := setupTracing()
	if err != nil {
		return abort(fmt.Errorf("set up tracing: %w", err))
	}
	apiLn, metricsLn, err := listen()
	if err != nil {
		return abort(err, exitStep{name: "flush traces", run: shutdownTracing})
	}
	return shutdownTracing, apiLn, metricsLn, nil
}

// exitStep is one step of the exit sequence after the drain.
type exitStep struct {
	name string
	run  func(context.Context) error
}

// runExitSteps runs steps in the order given, all under ctx's one deadline.
//
// A step that overruns leaves the steps after it an expired context rather than a budget of their own, so the sequence as a whole cannot outlast the pod's grace.
// Each still runs, so it can do what needs no waiting and log what it dropped.
// The logger comes from ctx, as serve's does.
func runExitSteps(ctx context.Context, steps ...exitStep) {
	log := logr.FromContextOrDiscard(ctx)
	for _, st := range steps {
		if err := st.run(ctx); err != nil {
			log.Error(err, "exit step did not finish", "step", st.name)
		}
	}
}

// serve answers on both listeners until ctx ends, then drains: it returns only once in-flight requests have
// finished or linger plus grace has run out, so the caller returning ends nothing that was still being answered.
// The error is a serving failure before any signal; a request cut at the grace is logged, not returned.
//
// linger is the time between the signal and the drain during which every response asks its client to close the
// connection it came on.
// Shutdown closes each idle keep-alive connection at once, and a client that had just taken one of those from its
// pool has already written its request onto it, so it reads EOF with nothing answered.
// HTTP/1.1 gives the server no way to warn a client off an idle connection, and a client may not resend a POST on
// its own, so such a request fails outright.
// gwha-run-2's rolling restart lost one request with exactly that signature: a reused connection, EOF 0.14 ms after the send.
// During the linger each connection the client uses again is answered and then closed, and the client dials a new one
// to a Pod still in the endpoints, so the drain only closes connections that carried nothing for the whole linger.
// It ends early once every API connection has closed, so a gateway nobody is talking to stops as before.
func serve(ctx context.Context, api *http.Server, apiLn net.Listener,
	metrics *http.Server, metricsLn net.Listener, grace, linger time.Duration, stopAdmitter func()) error {
	log := logr.FromContextOrDiscard(ctx)
	var draining atomic.Bool
	var open atomic.Int64
	inner := api.Handler
	api.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Set before the handler runs, so the header goes out with a stream's first bytes as well.
		// net/http closes the connection after a response that carries it, and the client does not reuse it.
		if draining.Load() {
			w.Header().Set("Connection", "close")
		}
		inner.ServeHTTP(w, r)
	})
	connState := api.ConnState
	api.ConnState = func(c net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
		if connState != nil {
			connState(c, st)
		}
	}
	go func() {
		// ErrServerClosed is what Shutdown produces and is not a failure; reporting it would put an error in
		// the log of every clean stop.
		if err := metrics.Serve(metricsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error(err, "metrics server stopped")
		}
	}()
	served := make(chan error, 1)
	go func() { served <- api.Serve(apiLn) }()

	// The drain runs here rather than in a goroutine of its own, because Serve returns ErrServerClosed the
	// moment Shutdown begins, not when it ends.
	// Returning on that, as this code once did, let main return and the process exit with every in-flight
	// request cut, which is the truncation the drain was written to prevent.
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	draining.Store(true)

	// Bounded, because Shutdown waits for every in-flight request and a stuck upstream would otherwise hold the
	// process until the kubelet's SIGKILL, and the graceful path would have bought nothing.
	// One deadline covers the linger and the drain, so a slow step cannot push the whole stop past linger plus grace.
	// The caller keeps that sum under the Pod's terminationGracePeriodSeconds, so the cut is this program's decision.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), linger+grace)
	defer cancel()
	// Metrics first: readiness lives on that listener, so closing it takes this Pod out of Service endpoints
	// before the API server stops accepting, and new requests stop arriving while the ones already here finish.
	if err := metrics.Shutdown(shutdownCtx); err != nil {
		log.Error(err, "metrics server did not shut down cleanly")
	}
	if linger > 0 {
		// The linger ends no later than the shared deadline, so time a slow metrics shutdown spent is taken from it.
		end := time.Now().Add(linger)
		if dl, ok := shutdownCtx.Deadline(); ok && dl.Before(end) {
			end = dl
		}
		lingerUntil(open.Load, end)
		log.Info("linger over; draining", "openConnections", open.Load())
	}
	if err := api.Shutdown(shutdownCtx); err != nil {
		log.Error(err, "in-flight requests were cut short by the shutdown deadline")
		// Shutdown gives up without closing what is still open, so those handlers would run on until the process
		// exits under them.
		// Closing the connections ends them now, as cut short, so they still reach their usage records.
		_ = api.Close()
	}
	// Last, because until Shutdown returns there are requests being admitted, and admission reads what these
	// scrapers publish.
	// Stopping them first left the guard failing open over the whole drain.
	stopAdmitter()
	return nil
}

// lingerUntil waits until open reports no connection or deadline has passed, whichever is first.
// It polls rather than waiting on the connection hook, because a hook that blocked would stall net/http's own
// accounting of the connection it reports.
func lingerUntil(open func() int64, deadline time.Time) {
	for open() > 0 && time.Now().Before(deadline) {
		time.Sleep(min(50*time.Millisecond, time.Until(deadline)))
	}
}

// The two values --rate-limit-store accepts.
const (
	rateLimitStoreMemory = "memory"
	rateLimitStoreRedis  = "redis"
)

// rateLimitFlags is what --rate-limit-* parsed into.
type rateLimitFlags struct {
	store        string
	passwordFile string
	tls          bool
	caFile       string
	redis        gateway.RedisRateLimitConfig
}

// tlsConfig is what both Redis stores connect with, or nil for plaintext.
//
// A CA file without the TLS flag is refused, because the gateway would otherwise connect in plaintext while its flags
// read as if it did not.
func (f rateLimitFlags) tlsConfig() (*tls.Config, error) {
	if !f.tls {
		if f.caFile != "" {
			return nil, errors.New("--rate-limit-redis-ca-file needs --rate-limit-redis-tls")
		}
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if f.caFile == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(f.caFile)
	if err != nil {
		return nil, fmt.Errorf("read --rate-limit-redis-ca-file: %w", err)
	}
	cfg.RootCAs = x509.NewCertPool()
	if !cfg.RootCAs.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("--rate-limit-redis-ca-file %s holds no certificate", f.caFile)
	}
	return cfg, nil
}

// noopClose is the close function of a store that holds nothing to release.
func noopClose() error { return nil }

// installRateLimiter puts the store the flags name on s and returns the function that releases it.
//
// The shared store is refused with a holding admission mode before anything is built, because each replica would
// keep its own budget or turn order, and the shared store is the declaration that there may be several.
// An unknown store is refused rather than defaulted, for the same reason an unknown admission mode is: a typo must
// stop the gateway, not quietly run the store that multiplies limits.
func installRateLimiter(s *gateway.Server, f rateLimitFlags, mode gateway.AdmissionMode) (func() error, error) {
	switch f.store {
	case rateLimitStoreMemory:
		s.InitRateLimiter()
		return noopClose, nil
	case rateLimitStoreRedis:
		if err := gateway.CheckSharedStoreAdmission(mode); err != nil {
			return nil, err
		}
		cfg := f.redis
		var err error
		if cfg.TLS, err = f.tlsConfig(); err != nil {
			return nil, err
		}
		if f.passwordFile != "" {
			raw, err := os.ReadFile(f.passwordFile)
			if err != nil {
				return nil, fmt.Errorf("read --rate-limit-redis-password-file: %w", err)
			}
			cfg.Password = strings.TrimSpace(string(raw))
			// An empty file would connect without a password and fail every call, which the local policy would hide.
			if cfg.Password == "" {
				return nil, fmt.Errorf("--rate-limit-redis-password-file %s is empty", f.passwordFile)
			}
		}
		return s.InitSharedRateLimiter(cfg)
	default:
		return nil, fmt.Errorf("unknown --rate-limit-store %q: want memory or redis", f.store)
	}
}

// inflightFlags is what --tenant-max-inflight and --tenant-inflight-lease-ttl parsed into.
type inflightFlags struct {
	caps      string
	leaseTTL  time.Duration
	keyPrefix string
}

// checkInflightKeyPrefix refuses in-flight keys that a second deployment, or the rate limit's own keys, could share.
// A deployment that moved its rate limit keys to share a Redis with another has said it shares one, and left at the
// default the in-flight keys of both would still be one set of slots.
// A prefix that begins the other could make a tenant's key of one store read as a key of the other.
// The rate limit has two, one for the request buckets and one for the token budgets.
func checkInflightKeyPrefix(rateLimitPrefix, inflightPrefix string) error {
	if inflightPrefix == "" {
		return errors.New("--tenant-inflight-redis-key-prefix must not be empty")
	}
	if rateLimitPrefix != gateway.DefaultRedisKeyPrefix && inflightPrefix == gateway.DefaultInflightKeyPrefix {
		return fmt.Errorf("--rate-limit-redis-key-prefix is %q, so set --tenant-inflight-redis-key-prefix too: "+
			"at its default every deployment on this Redis would share in-flight slots", rateLimitPrefix)
	}
	for _, used := range []string{rateLimitPrefix, gateway.TokenKeyPrefix(rateLimitPrefix)} {
		if strings.HasPrefix(used, inflightPrefix) || strings.HasPrefix(inflightPrefix, used) {
			return fmt.Errorf("--tenant-inflight-redis-key-prefix %q overlaps %q, which --rate-limit-redis-key-prefix %q puts keys under",
				inflightPrefix, used, rateLimitPrefix)
		}
	}
	return nil
}

// installHeldLimits sets the two limits on requests being held: the replica's own bound, then the tenant in-flight cap.
// They are set together so that main has one failure to report, which keeps it under the complexity bound.
func installHeldLimits(s *gateway.Server, replica gateway.ReplicaLimits, rl rateLimitFlags, f inflightFlags) (func() error, error) {
	if err := s.SetReplicaLimits(replica); err != nil {
		return nil, fmt.Errorf("--replica-max-requests and --replica-tenant-max-requests: %w", err)
	}
	return installInflightLimiter(s, rl, f)
}

// installInflightLimiter puts the count of open requests on the store --rate-limit-store names, with the caps of --tenant-max-inflight.
//
// The store is built when the flag caps nobody too, because a GPUQuotaPolicy can cap a tenant while the gateway runs.
// A store that cannot be built then does not stop the gateway: no flag asked for it, and a deployment without a cap started before policies had one.
// Its tenants without a cap are served, and one a policy caps is refused, because there is nothing to count it on.
func installInflightLimiter(s *gateway.Server, rl rateLimitFlags, f inflightFlags) (func() error, error) {
	limits, err := gateway.ParseInflightLimits(f.caps)
	if err != nil {
		return nil, fmt.Errorf("--tenant-max-inflight: %w", err)
	}
	switch rl.store {
	case rateLimitStoreMemory:
		return s.InitInflightLimiter(limits, nil)
	case rateLimitStoreRedis:
		closeStore, err := installSharedInflight(s, rl, f, limits)
		if err != nil && !limits.Enabled() {
			ctrl.Log.WithName("inflight").Info("open requests cannot be counted on this Redis, so a tenant whose policy sets "+
				"maxOpenRequests is refused until the gateway is restarted with a store that can", "reason", err.Error())
			return noopClose, nil
		}
		return closeStore, err
	default:
		return nil, fmt.Errorf("unknown --rate-limit-store %q: want memory or redis", rl.store)
	}
}

// installSharedInflight puts the count on the Redis the rate limit uses.
//
// The flag's caps are refused unless the failure policy is closed.
// The local policy answers an outage from each replica's own bucket, and the in-flight store has no such fallback: it refuses.
// A deployment that set both flags would be told one thing and run another.
// A policy's cap says itself that an outage refuses its tenant, so it needs no such flag.
func installSharedInflight(s *gateway.Server, rl rateLimitFlags, f inflightFlags, limits gateway.InflightLimits) (func() error, error) {
	if limits.Enabled() && rl.redis.FailurePolicy != gateway.RedisFailureClosed {
		return nil, fmt.Errorf("--tenant-max-inflight on the redis store needs --rate-limit-redis-failure-policy=closed, not %q: "+
			"the in-flight store has no local fallback", rl.redis.FailurePolicy)
	}
	if err := checkInflightKeyPrefix(rl.redis.KeyPrefix, f.keyPrefix); err != nil {
		return nil, err
	}
	cfg := gateway.RedisInflightConfig{
		Addr:      rl.redis.Addr,
		KeyPrefix: f.keyPrefix,
		Timeout:   rl.redis.Timeout,
		LeaseTTL:  f.leaseTTL,
	}
	var err error
	if cfg.TLS, err = rl.tlsConfig(); err != nil {
		return nil, err
	}
	if rl.passwordFile != "" {
		raw, err := os.ReadFile(rl.passwordFile)
		if err != nil {
			return nil, fmt.Errorf("read --rate-limit-redis-password-file: %w", err)
		}
		cfg.Password = strings.TrimSpace(string(raw))
	}
	return s.InitInflightLimiter(limits, &cfg)
}

// envOr returns the environment value for key or def when unset.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// admitterFlags bundles every admission-mode flag value newAdmitter needs, since the three modes
// together take more parameters than reads well as a positional argument list.
type admitterFlags struct {
	staticRate    float64
	staticBurst   int
	longThreshold int
	kv            gateway.KVAwareConfig

	prospectivePrefill int
	prospectiveStreams int

	serialMaxHold time.Duration
	fixedSpacing  time.Duration
	fixedMaxHold  time.Duration
}

// noopStop is the stop function newAdmitter returns for modes that start no background work.
func noopStop() {}

// newAdmitter builds the gateway.Admitter matching mode and a stop function the caller must
// invoke on shutdown, or an error if mode is not recognized.
//
// Design rationale (design spec Build order section, step 2 vs step 3): off and static-cap start
// no scrapers, so their stop function is a no-op; kv-aware's is scraperManager.Stop, returned by
// gateway.NewKVAwareAdmitter, so every backend's scrape goroutine actually stops on shutdown
// rather than leaking.
//
// An unrecognized mode string fails startup rather than silently falling back to a different
// mode: a typo in --admission-mode must stop the gateway, not silently disable the guard.
func newAdmitter(mode gateway.AdmissionMode, f admitterFlags) (gateway.Admitter, func(), error) {
	switch mode {
	case gateway.AdmissionOff:
		return gateway.NewOffAdmitter(), noopStop, nil
	case gateway.AdmissionStaticCap:
		return gateway.NewStaticCapAdmitter(f.staticRate, f.staticBurst, f.longThreshold), noopStop, nil
	case gateway.AdmissionKVAware:
		admitter, stop := gateway.NewKVAwareAdmitter(f.kv)
		return admitter, stop, nil
	case gateway.AdmissionProspective:
		// A cap of zero would refuse every standard request and look like a guard working perfectly.
		if f.prospectivePrefill <= 0 || f.prospectiveStreams <= 0 {
			return nil, noopStop, fmt.Errorf("prospective mode needs --admission-prospective-prefill-tokens and "+
				"--admission-prospective-streams above zero, got %d and %d", f.prospectivePrefill, f.prospectiveStreams)
		}
		return gateway.NewProspectiveAdmitter(f.prospectivePrefill, f.prospectiveStreams), noopStop, nil
	case gateway.AdmissionSerialPrefill:
		// No default hold: zero would refuse every request that ever had to wait, and look like a rule working.
		if f.serialMaxHold <= 0 {
			return nil, noopStop, fmt.Errorf("serial-prefill mode needs --admission-serial-prefill-max-hold above zero, got %s", f.serialMaxHold)
		}
		return gateway.NewSerialPrefillAdmitter(f.serialMaxHold), noopStop, nil
	case gateway.AdmissionFixedSpacing:
		// Neither has a default: a zero spacing is admission off under another name, and a zero hold refuses everyone.
		if f.fixedSpacing <= 0 || f.fixedMaxHold <= 0 {
			return nil, noopStop, fmt.Errorf("fixed-spacing mode needs --admission-fixed-spacing and "+
				"--admission-fixed-spacing-max-hold above zero, got %s and %s", f.fixedSpacing, f.fixedMaxHold)
		}
		return gateway.NewFixedSpacingAdmitter(f.fixedSpacing, f.fixedMaxHold), noopStop, nil
	default:
		return nil, noopStop, fmt.Errorf("unknown admission mode %q", mode)
	}
}

// usageFlags are the command-line settings of the usage ledger.
type usageFlags struct {
	ledgerPath, pricesPath, tokenFile string
	retention                         time.Duration
	spoolDir                          string
	spoolMaxBytes                     int64
	spoolFsyncInterval                time.Duration
	otlpEndpoint, otlpCAFile          string
}

// startUsageLedger turns the usage ledger on when its path is set, and returns the steps exit must run to close it.
// A setting that cannot work is an error, so the process stops before it listens rather than run without what the
// operator asked for.
func startUsageLedger(ctx context.Context, s *gateway.Server, f usageFlags) ([]exitStep, error) {
	if f.ledgerPath == "" {
		if f.pricesPath != "" || f.tokenFile != "" || f.spoolDir != "" || f.otlpEndpoint != "" || f.otlpCAFile != "" {
			return nil, fmt.Errorf("--usage-prices-path, --usage-bearer-token-file, --usage-spool-dir, " +
				"--usage-otlp-endpoint and --usage-otlp-ca-file need --usage-ledger-path")
		}
		// Said on every such start, because a gateway cannot see how many replicas it runs beside, and nothing downstream
		// can tell unmetered requests from no requests.
		logr.FromContextOrDiscard(ctx).Info("this gateway does not meter usage: no request it serves is recorded or can " +
			"be billed; set --usage-ledger-path to meter it")
		return nil, nil
	}
	if f.tokenFile != "" {
		if err := s.RequireUsageBearerTokenFile(f.tokenFile); err != nil {
			return nil, err
		}
	}
	// Refused rather than served open: the report names every tenant and what each was served.
	if !s.UsageAuthenticated() {
		return nil, fmt.Errorf("--usage-ledger-path needs --usage-bearer-token-file or --metrics-bearer-token-file; " +
			"the usage report is never served unauthenticated")
	}
	if f.retention < 0 {
		return nil, fmt.Errorf("--usage-retention must not be negative")
	}
	var prices usage.Prices
	if f.pricesPath != "" {
		var err error
		if prices, err = usage.LoadPrices(f.pricesPath); err != nil {
			return nil, err
		}
	}
	// The meter is made before the recorder, so the records a spool replays at start are counted like any other.
	meter, metricsExit, err := startUsageMetrics(ctx, f.otlpEndpoint, f.otlpCAFile)
	if err != nil {
		return nil, err
	}
	store, err := usage.Open(f.ledgerPath)
	if err != nil {
		runExitSteps(ctx, metricsExit...)
		return nil, err
	}
	log := logr.FromContextOrDiscard(ctx)
	// The spool reports failed fsyncs, reads and deletes here too; none of them loses a record by itself, and every
	// record that is lost is counted in the lost-records series.
	onError := func(err error) {
		log.Error(err, "usage ledger or spool I/O failed")
	}
	var rec *usage.Recorder
	if f.spoolDir == "" {
		rec = usage.NewRecorder(store, usageQueue, gateway.ObserveUsageWritten(meter), onError)
	} else {
		// The spool is opened before the gateway listens, so what a previous process left is queued ahead of every new
		// record.
		sp, err := usage.OpenSpool(f.spoolDir, f.spoolMaxBytes, f.spoolFsyncInterval)
		if err != nil {
			_ = store.Close()
			runExitSteps(ctx, metricsExit...)
			return nil, err
		}
		if sp.Recovered() > 0 || sp.Torn() > 0 {
			log.Info("usage spool holds records a previous process left; writing them first, and those already in the "+
				"ledger insert nothing", "records", sp.Recovered(), "tornTailsCountedLost", sp.Torn())
		}
		if err := sp.CheckpointProblem(); err != nil {
			log.Error(err, "usage spool checkpoint not trusted; replaying every segment, which can insert rows retention "+
				"already deleted")
		}
		rec = usage.NewSpooledRecorder(store, sp, gateway.ObserveUsageWritten(meter), onError)
	}
	ledger := &gateway.UsageLedger{Store: store, Recorder: rec, Prices: prices}
	s.RecordUsage(ledger)
	if f.retention > 0 {
		go ledger.KeepFor(ctx, f.retention, usagePruneEvery)
	}
	// The metrics flush comes after the ledger closes, because the close writes the queue and each row it inserts
	// moves the counters; flushed earlier, the last export would miss them.
	return append(usageExitSteps(ledger), metricsExit...), nil
}

// usageExitSteps are the ledger's part of exit, in this order: the handlers still unwinding submit their records, the
// recorder writes its queue, then the store closes.
// Closing the recorder first would drop the records of every request the shutdown deadline cut.
// Both run under exit's one deadline; whatever is still unsettled when it passes is counted lost, once.
func usageExitSteps(ledger *gateway.UsageLedger) []exitStep {
	return []exitStep{
		{name: "drain usage records", run: func(ctx context.Context) error {
			if n := ledger.Drain(ctx); n > 0 {
				return fmt.Errorf("%d requests still running at exit were served and not recorded", n)
			}
			return nil
		}},
		{name: "close usage ledger", run: func(ctx context.Context) error {
			if !ledger.Recorder.CloseContext(ctx) {
				// The store is left open: the writer may still be inside a transaction on it.
				return fmt.Errorf("the usage ledger writer did not finish before exit; %d records lost in this process, "+
					"%d left in the spool for the next start", ledger.Recorder.Lost(), ledger.Recorder.Deferred())
			}
			// The run ends cleanly only here, after the writer finished: losses counted in this process go into the file
			// first, and a failure leaves the open-run marker, so the next start records the loss from the floor instead.
			endErr := ledger.Recorder.EndRun(ctx, ledger.Store)
			if err := ledger.Store.Close(); err != nil {
				return errors.Join(endErr, err)
			}
			if endErr != nil {
				return endErr
			}
			lost, deferred := ledger.Recorder.Lost(), ledger.Recorder.Deferred()
			if lost > 0 || deferred > 0 {
				return fmt.Errorf("%d usage records were lost in this process, and %d were left in the spool for the "+
					"next start", lost, deferred)
			}
			return nil
		}},
	}
}
