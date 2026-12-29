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
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	// Prefer Google's vetted token-bucket limiter over a hand-rolled one (design spec Components section).
	"golang.org/x/time/rate"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// ErrNoPolicy is the sentinel reported when no GPUQuotaPolicy targets the tenant.
//
// Design rationale (design spec Identity model section): a tenant with zero policies must get a 403.
//
// This signals "policy not provisioned" rather than a read failure, so the caller translates it to 403.
var ErrNoPolicy = errors.New("no GPUQuotaPolicy for tenant")

// PolicyTenantIndex is the cache index of GPUQuotaPolicy by spec.tenant.
const PolicyTenantIndex = "spec.tenant"

// PolicyTenantIndexer is the index's extractor, shared with tests so their client selects as the cache does.
func PolicyTenantIndexer(o client.Object) []string {
	return []string{o.(*platformv1.GPUQuotaPolicy).Spec.Tenant}
}

// policyForTenant returns the single GPUQuotaPolicy governing tenant, or ErrNoPolicy if none exists.
//
// Design rationale (design spec Identity model section): GPUQuotaPolicy is cluster-scoped and nothing stops two policies from sharing a spec.tenant.
//
// Limiter state must not become non-deterministic in that case, so exactly one is chosen by a deterministic rule: the oldest creationTimestamp wins, and ties break on ascending name.
func (s *Server) policyForTenant(ctx context.Context, tenant string) (*platformv1.GPUQuotaPolicy, error) {
	// Only the tenant's own policies are read, through the index NewCache registers.
	// Reading all of them copied every policy on the platform for each request.
	var list platformv1.GPUQuotaPolicyList
	if err := s.Client.List(ctx, &list, client.MatchingFields{PolicyTenantIndex: tenant}); err != nil {
		// A read failure (e.g. an API server error) propagates as-is.
		return nil, err
	}

	// Pick the oldest policy among those matching the tenant.
	var oldest *platformv1.GPUQuotaPolicy
	for i := range list.Items {
		p := &list.Items[i]
		// The index already selected by tenant.
		// The check stays so that an index that ever drifts from this field cannot hand a tenant another's policy.
		if p.Spec.Tenant != tenant {
			continue
		}
		if oldest == nil || olderPolicy(p, oldest) {
			oldest = p
		}
	}

	if oldest == nil {
		// No policy targets this tenant.
		return nil, ErrNoPolicy
	}
	return oldest, nil
}

// olderPolicy reports whether a takes precedence over b.
//
// The earlier creationTimestamp wins, and on an exact tie the lexicographically smaller name wins.
func olderPolicy(a, b *platformv1.GPUQuotaPolicy) bool {
	if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		// Same timestamp, so tie-break on ascending name.
		return a.Name < b.Name
	}
	return a.CreationTimestamp.Before(&b.CreationTimestamp)
}

// RateLimiter decides whether a tenant's request is within its GPUQuotaPolicy's rate limit.
//
// A refusal reports how long until the next token, or zero when there is no wait to report.
// An error means the limiter could not decide at all, which the caller answers with 503 rather than 429, because
// nobody measured the tenant over its budget.
// A nil rl is an unlimited tenant and is always allowed.
//
// Two stores implement it: bucketRegistry in this process, and redisLimiter shared by every replica
// (docs/superpowers/specs/2026-11-21-gateway-shared-ratelimit-design.md).
type RateLimiter interface {
	Decide(ctx context.Context, tenant string, rl *platformv1.GPUQuotaRateLimit) (allowed bool, wait time.Duration, err error)
}

// bucketRegistry holds one token-bucket limiter per tenant.
//
// Design rationale (design spec Components section): a map[tenant]*rate.Limiter.
//
// Each process has its own map, so N replicas on this store multiply a tenant's limit by N, measured at 1.95x for
// two (experiments/gateway-replica-limit); the redis store is what runs more than one.
//
// Concurrent requests read and write the map, so a Mutex guards it.
//
// A tenant that stays away until its bucket is full again is forgotten, so the map holds the tenants of late and
// not every tenant the process has ever served; forgetIdle says why that changes no decision.
type bucketRegistry struct {
	// mu guards buckets against concurrent access, since Go's built-in map is not safe for concurrent writes.
	mu sync.Mutex
	// buckets maps a tenant name to that tenant's bucket.
	buckets map[string]*trackedBucket
	// swept is when forgetIdle last went through buckets.
	swept time.Time
	// now is the clock; nil is the wall clock.
	now func() time.Time
}

// idleSweepEvery is how often per-tenant state is looked through for entries to forget.
// Going through it on every request would cost each request a pass over every tenant.
const idleSweepEvery = time.Minute

// clock reads now, or the wall clock when a test set none.
func (b *bucketRegistry) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// forgetIdle drops every bucket that has refilled completely; the caller holds mu.
//
// A full bucket and a new one are the same bucket, because a new limiter starts full.
// So a tenant that comes back finds exactly the tokens it would have had, and staying away earns nothing.
// A bucket that is not yet full is kept however long its tenant has been away.
//
// One case differs: a policy whose burst was raised while its tenant was forgotten starts full at the new burst,
// where the kept bucket would have had to refill the difference.
func (b *bucketRegistry) forgetIdle(now time.Time) {
	if now.Sub(b.swept) < idleSweepEvery {
		return
	}
	b.swept = now
	for tenant, tb := range b.buckets {
		if tb.limiter.TokensAt(now) >= float64(tb.limiter.Burst()) {
			delete(b.buckets, tenant)
		}
	}
}

// trackedBucket pairs a limiter with the policy values (rpm, burst) it was built from.
//
// Keeping those values alongside the limiter is what lets Allow detect a changed policy and refresh the limiter.
type trackedBucket struct {
	limiter *rate.Limiter
	// rpm is the requestsPerMinute currently in effect, used to detect policy changes.
	rpm int32
	// burst is the burst currently in effect, used to detect policy changes.
	burst int32
}

// newBucketRegistry returns an empty bucketRegistry with buckets pre-initialized via make, since inserting into a nil map panics.
func newBucketRegistry() *bucketRegistry {
	return &bucketRegistry{buckets: make(map[string]*trackedBucket)}
}

// configured reports whether the registry was ever installed, so a caller can tell an unfinished Server from
// a tenant that is genuinely over budget.
// Nil-safe by design: that is the only case it exists to answer.
func (b *bucketRegistry) configured() bool { return b != nil }

// Decide is Reserve as a RateLimiter; the memory store always decides, so it never returns an error.
func (b *bucketRegistry) Decide(ctx context.Context, tenant string, rl *platformv1.GPUQuotaRateLimit) (bool, time.Duration, error) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("ratelimit.store", "memory"), attribute.String("ratelimit.decided_by", "local"))
	ok, wait := b.Reserve(tenant, rl)
	return ok, wait, nil
}

// Allow reports whether tenant may issue a request now, consuming one token if so.
//
// false means the tenant is over its limit and the caller translates it to a 429 rate_limited.
func (b *bucketRegistry) Allow(tenant string, rl *platformv1.GPUQuotaRateLimit) bool {
	ok, _ := b.Reserve(tenant, rl)
	return ok
}

// Reserve is Allow that also reports, on a refusal, how long until the tenant's next token, for Retry-After.
// A refusal with no wait to report returns zero, and the caller then sends no hint rather than a made-up one.
//
// Design rationale (design spec Components and Request flow step 4).
//
//   - a nil rateLimit means an unlimited tenant, so always allow
//   - per-second rate = requestsPerMinute / 60, since feeding the per-minute value straight in would run 60× fast
//   - on a policy change, refresh via SetLimit/SetBurst instead of rebuilding, which preserves accumulated tokens
func (b *bucketRegistry) Reserve(tenant string, rl *platformv1.GPUQuotaRateLimit) (bool, time.Duration) {
	// A nil REGISTRY is an assembly fault, not a runtime state: main always calls InitRateLimiter, and a
	// Server without it is one nobody finished building.
	// It is refused rather than allowed because a limiter that cannot function must not answer "within
	// budget" — that would serve unlimited traffic under a configuration that says otherwise, and nothing
	// anywhere would say so.
	//
	// The comment on InitRateLimiter claimed the gateway guarded this case.
	// It did not: with a non-nil policy the next line dereferenced b and the request panicked.
	if b == nil {
		return false, 0
	}
	// A nil rl means this tenant has no gateway rate limit, so it always passes.
	if rl == nil {
		return true, 0
	}

	// Convert the per-minute policy value to a per-second refill rate, going through float64 first so integer division does not truncate the fraction.
	limit := rate.Limit(float64(rl.RequestsPerMinute) / 60.0)
	burst := int(rl.Burst)

	b.mu.Lock()
	// Read under the lock, so the times the limiters see never run backwards between two requests.
	now := b.clock()
	b.forgetIdle(now)
	tb, ok := b.buckets[tenant]
	if !ok {
		// First time seeing this tenant, so build and register a limiter, which starts out full.
		tb = &trackedBucket{
			limiter: rate.NewLimiter(limit, burst),
			rpm:     rl.RequestsPerMinute,
			burst:   rl.Burst,
		}
		b.buckets[tenant] = tb
	} else if tb.rpm != rl.RequestsPerMinute || tb.burst != rl.Burst {
		// The policy values changed, so update the limiter in place rather than discarding it.
		//
		// Rebuilding would refill the bucket and hand a free burst to any tenant whose policy was edited.
		tb.limiter.SetLimitAt(now, limit)
		tb.limiter.SetBurstAt(now, burst)
		tb.rpm = rl.RequestsPerMinute
		tb.burst = rl.Burst
	}
	// The token is taken under the registry's lock.
	// Outside it, forgetIdle could drop a full bucket between a request finding it and spending from it, and the
	// tenant's next request would start a new full one: a token spent and never counted.
	//
	// Allow decides, and the wait is read afterwards without taking anything.
	// Reserving to learn the wait and cancelling on refusal was tried and put the bucket in debt: a reservation
	// cancelled after a later one was taken restores nothing, so overlapping refusals spent tokens no request used.
	allowed := tb.limiter.AllowN(now, 1)
	limiter := tb.limiter
	b.mu.Unlock()
	if allowed {
		return true, 0
	}
	// The read can race a concurrent refill or spend, so the hint is approximate; it never moves the bucket.
	missing := 1 - limiter.TokensAt(now)
	if missing <= 0 || limiter.Limit() <= 0 {
		return false, 0
	}
	return false, time.Duration(missing / float64(limiter.Limit()) * float64(time.Second))
}
