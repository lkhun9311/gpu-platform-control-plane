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
	"crypto/tls"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/redis/go-redis/v9"
	"sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/tracing"
)

// RedisFailurePolicy is what the shared limiter does with a request while Redis cannot answer.
type RedisFailurePolicy string

const (
	// RedisFailureLocal decides by this replica's own in-memory bucket, so an outage costs at most N times the limit across N replicas.
	RedisFailureLocal RedisFailurePolicy = "local"
	// RedisFailureClosed refuses with 503, for a deployment where over-admission costs more than refusal.
	RedisFailureClosed RedisFailurePolicy = "closed"
)

const (
	// DefaultRedisKeyPrefix carries a layout version, so a later hash layout takes a new prefix rather than misreading this one.
	DefaultRedisKeyPrefix = "gpuaas:gateway:ratelimit:v1:"
	// DefaultRedisTimeout bounds one call; a same-cluster Redis answers in well under a millisecond, and the limiter sits in front of requests that take seconds.
	DefaultRedisTimeout = 100 * time.Millisecond
	// redisBreakerCooldown is how long a replica stops calling Redis after a failure, so an outage does not add the timeout to every request.
	redisBreakerCooldown = time.Second
)

// ErrRateLimitUnavailable is the closed policy's answer while Redis cannot decide.
var ErrRateLimitUnavailable = errors.New("shared rate limit store unavailable")

// RedisRateLimitConfig is everything the shared limiter is built from.
type RedisRateLimitConfig struct {
	Addr          string
	Password      string
	KeyPrefix     string
	Timeout       time.Duration
	FailurePolicy RedisFailurePolicy
	// TLS, when set, is how every connection is made; nil speaks plaintext.
	TLS *tls.Config
}

// Validate refuses a configuration that could not mean what it says.
// An empty address is refused rather than defaulted, because a gateway pointed at no Redis would run degraded forever and look configured.
func (c RedisRateLimitConfig) Validate() error {
	if c.Addr == "" {
		return errors.New("the redis rate limit store needs an address")
	}
	if c.KeyPrefix == "" {
		return errors.New("the redis rate limit store needs a key prefix")
	}
	// Without the colon, the request bucket of a tenant whose name starts with ".tokens:" is another tenant's token budget.
	if !strings.HasSuffix(c.KeyPrefix, ":") {
		return fmt.Errorf("the redis rate limit key prefix %q must end in a colon, which keeps request buckets and token budgets apart: use %q",
			c.KeyPrefix, c.KeyPrefix+":")
	}
	if c.Timeout <= 0 {
		return fmt.Errorf("the redis rate limit timeout must be above zero, got %s", c.Timeout)
	}
	// tokenBudgetScript keeps the edit in force for a minute past its last use, and a call that waited longer could bring an older one back.
	if c.Timeout >= time.Minute {
		return fmt.Errorf("the redis rate limit timeout must be under a minute, got %s", c.Timeout)
	}
	switch c.FailurePolicy {
	case RedisFailureLocal, RedisFailureClosed:
		return nil
	}
	return fmt.Errorf("unknown redis failure policy %q: want local or closed", c.FailurePolicy)
}

// tokenBucketScript is the whole limiter: refill, spend and write in one step Redis runs to completion before any other command.
// That is what makes N replicas share one budget: no replica can read the last token between another's read and write.
//
// Time comes from Redis TIME, so every replica refills on one clock; since Redis 5 a script's writes replicate as
// effects, which is what allows a non-deterministic TIME before a write.
// ts never moves backwards, so a Redis clock that steps back stalls refill instead of granting tokens.
// rate and burst arrive on every call, so a policy edit keeps the tokens already accumulated, as SetLimit and SetBurst do
// in the memory store.
// The time since the last call is refilled at the rate and capped at the burst that were in force over it, stored with
// the bucket, and only then is the new policy applied, as rate.Limiter's SetLimitAt advances before it switches.
// Refilling the whole gap at the new rate would hand a tenant whose rate was raised a burst it never accrued.
// The key expires once the bucket would be full again, and a missing key reads as full, so expiry discards nothing.
// Numbers are written with %.17g because Redis would otherwise format them with fewer digits, and ts in microseconds
// has sixteen.
//
// KEYS[1] is the tenant's hash; ARGV[1] is requestsPerMinute and ARGV[2] is burst.
// It returns {1, 0} when admitted and {0, microseconds until one token} when refused, the wait 0 when there is none.
var tokenBucketScript = redis.NewScript(`
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])
local per_us = tonumber(ARGV[1]) / 60000000
local burst = tonumber(ARGV[2])
local s = redis.call('HMGET', KEYS[1], 'tokens', 'ts', 'rpm', 'burst')
local tokens = tonumber(s[1])
local ts = tonumber(s[2])
local prev_per_us = per_us
local prev_burst = burst
if tonumber(s[3]) ~= nil and tonumber(s[4]) ~= nil then
  prev_per_us = tonumber(s[3]) / 60000000
  prev_burst = tonumber(s[4])
end
if tokens == nil or ts == nil then
  tokens = burst
  ts = now
end
if now > ts then
  if prev_per_us > 0 then
    tokens = tokens + (now - ts) * prev_per_us
  end
  ts = now
end
if tokens > prev_burst then
  tokens = prev_burst
end
if tokens > burst then
  tokens = burst
end
local allowed = 0
local wait = 0
if tokens >= 1 then
  tokens = tokens - 1
  allowed = 1
elseif per_us > 0 then
  wait = math.ceil((1 - tokens) / per_us)
end
redis.call('HSET', KEYS[1], 'tokens', string.format('%.17g', tokens), 'ts', string.format('%.17g', ts),
  'rpm', ARGV[1], 'burst', ARGV[2])
if per_us > 0 then
  redis.call('PEXPIRE', KEYS[1], math.ceil(burst / per_us / 1000) + 1000)
else
  redis.call('PEXPIRE', KEYS[1], 86400000)
end
return {allowed, wait}
`)

// redisLimiter is the RateLimiter every gateway replica shares through one Redis.
type redisLimiter struct {
	client  *redis.Client
	prefix  string
	timeout time.Duration
	policy  RedisFailurePolicy
	// local decides under the local policy while Redis cannot, with the memory store's own code.
	local *bucketRegistry
	// localTokens is local for the token budgets.
	localTokens *tokenBudgets
	// mu guards the breaker's state, so Decide reads it whole and a call's result changes it whole.
	mu sync.Mutex
	// openUntil is the time before which this replica does not call Redis, the breaker after a failure.
	openUntil time.Time
	// gen counts the breaker's transitions: a failure that opens it, and a success that ends an outage.
	// A call carries the gen it started under, and its result moves the state only if no transition came between.
	// So a call that started before a failure cannot end the outage that failure began, and a call that started
	// before a recovery cannot begin a new outage; the first result after a transition decides the next one.
	gen uint64
	// down is the state the gauge and the log report, written under mu and atomic so a test can read it without it.
	down atomic.Bool
	// cooldown is redisBreakerCooldown, a field so a test can prove the breaker without waiting a second per case.
	cooldown time.Duration
}

// newRedisLimiter builds the limiter without contacting Redis, because under the local policy a gateway that starts
// during a Redis outage can still serve.
func newRedisLimiter(cfg RedisRateLimitConfig) (*redisLimiter, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	client := redis.NewClient(&redis.Options{
		Addr:         cfg.Addr,
		Password:     cfg.Password,
		TLSConfig:    cfg.TLS,
		DialTimeout:  cfg.Timeout,
		ReadTimeout:  cfg.Timeout,
		WriteTimeout: cfg.Timeout,
		// No retries: a script whose reply was lost may already have spent the token, and running it again would spend a second.
		MaxRetries: -1,
		// One dial per call: the client's default redials five times with backoff, which the call's deadline would cut short anyway.
		DialerRetries: 1,
		// The pool's default wait is the read timeout plus a second; an exhausted pool is a failure at the same bound as any other.
		// The call's context bounds it as well, so this states the bound rather than relying on that.
		PoolTimeout: cfg.Timeout,
		// Without this go-redis ignores the call's deadline on the socket and bounds each read by ReadTimeout alone, so an
		// EVALSHA answered NOSCRIPT and the EVAL after it could take twice the timeout and still succeed.
		// With it the whole call shares one bound.
		ContextTimeoutEnabled: true,
	})
	redisAvailable.Set(1)
	// The policy's series exists from start at 0, so a replica's first fallback is an increase a rate can see.
	// Created on the first fallback instead, it would be first scraped already at 1, and rate over it reads 0.
	redisDegraded.WithLabelValues(string(cfg.FailurePolicy))
	return &redisLimiter{
		client:      client,
		prefix:      cfg.KeyPrefix,
		timeout:     cfg.Timeout,
		policy:      cfg.FailurePolicy,
		local:       newBucketRegistry(),
		localTokens: newTokenBudgets(),
		cooldown:    redisBreakerCooldown,
	}, nil
}

// Close releases the connection pool.
func (l *redisLimiter) Close() error { return l.client.Close() }

// Decide runs the script for tenant, or decides by the failure policy while Redis cannot answer.
func (l *redisLimiter) Decide(ctx context.Context, tenant string, rl *platformv1.GPUQuotaRateLimit) (bool, time.Duration, error) {
	// An unlimited tenant needs no state, and must not depend on Redis being up.
	if rl == nil {
		return true, 0, nil
	}
	res, err := l.runDecision(ctx, tokenBucketScript, l.prefix+tenant,
		strconv.FormatInt(int64(rl.RequestsPerMinute), 10), strconv.FormatInt(int64(rl.Burst), 10))
	switch {
	case err != nil:
		return false, 0, err
	case res == nil:
		return l.degraded(tenant, rl)
	}
	return res[0] == 1, time.Duration(res[1]) * time.Microsecond, nil
}

// runDecision runs a deciding script on one key and returns its two values, or nil when the failure policy has to decide.
// An error is the caller leaving, which decides nothing.
func (l *redisLimiter) runDecision(ctx context.Context, script *redis.Script, key string, args ...any) ([]int64, error) {
	gen, open := l.admit()
	// The span is the gateway's step for this limit, so a slow or refused decision says which store made it and whether the breaker had already given up on Redis.
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("ratelimit.store", "redis"), attribute.Bool("ratelimit.breaker_open", open))
	if open {
		span.SetAttributes(attribute.String("ratelimit.decided_by", l.decidedWithoutRedis()))
		return nil, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	start := time.Now()
	res, err := script.Run(callCtx, l.client, []string{key}, args...).Int64Slice()
	redisSeconds.Observe(time.Since(start).Seconds())
	if err != nil {
		// A caller that left is not a Redis failure, and tripping the breaker on it would degrade every other tenant.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		redisErrors.Inc()
		l.trip(ctx, gen, err)
		// The kind only, because a Redis error names the store's address (review of #741).
		span.SetAttributes(attribute.String("error.type", tracing.ErrorType(err)))
		span.SetAttributes(attribute.String("ratelimit.decided_by", l.decidedWithoutRedis()))
		return nil, nil
	}
	if len(res) != 2 {
		// Only a different script could answer this, so it is a fault in this binary and is treated as Redis failing.
		redisErrors.Inc()
		l.trip(ctx, gen, fmt.Errorf("rate limit script returned %d values, want 2", len(res)))
		span.SetAttributes(attribute.String("ratelimit.decided_by", l.decidedWithoutRedis()))
		return nil, nil
	}
	l.answered(ctx, gen)
	span.SetAttributes(attribute.String("ratelimit.decided_by", "redis"))
	return res, nil
}

// decidedWithoutRedis names what decides while Redis cannot: the replica's own bucket under local, or nothing under closed.
func (l *redisLimiter) decidedWithoutRedis() string {
	if l.policy == RedisFailureLocal {
		return "local_fallback"
	}
	return "refused_closed"
}

// degraded decides without Redis, by the failure policy.
func (l *redisLimiter) degraded(tenant string, rl *platformv1.GPUQuotaRateLimit) (bool, time.Duration, error) {
	redisDegraded.WithLabelValues(string(l.policy)).Inc()
	if l.policy == RedisFailureLocal {
		ok, wait := l.local.Reserve(tenant, rl)
		return ok, wait, nil
	}
	return false, 0, ErrRateLimitUnavailable
}

// admit reads the breaker's state for one call: the gen the call starts under, and whether the breaker is open.
func (l *redisLimiter) admit() (uint64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.gen, time.Now().Before(l.openUntil)
}

// trip opens the breaker for the cooldown and logs the first failure of an outage, for a call that started under gen.
// A failure from a call that started before the latest transition opens nothing new.
// If the outage that transition began is still on, the failure extends its cooldown, since Redis is still failing.
// If a newer call has since found Redis answering, the failure is older than that answer and changes nothing.
func (l *redisLimiter) trip(ctx context.Context, gen uint64, err error) {
	l.mu.Lock()
	stale := gen != l.gen
	first := false
	switch {
	case !stale:
		l.gen++
		l.openUntil = time.Now().Add(l.cooldown)
		redisAvailable.Set(0)
		first = !l.down.Swap(true)
	case l.down.Load():
		l.openUntil = time.Now().Add(l.cooldown)
	}
	l.mu.Unlock()
	// The log is written outside the lock, so a slow log sink delays this request and not every request behind it.
	if first {
		log.FromContext(ctx).Error(err, "Redis rate limit store failed; deciding by the failure policy",
			"policy", string(l.policy), "cooldown", l.cooldown.String())
	}
}

// answered ends an outage once, for a call that started under gen.
// A call that started before the latest transition is ignored.
// Before a failure, the breaker that failure opened still routes new requests to the failure policy, and the gauge
// and the log must say what the request path does.
func (l *redisLimiter) answered(ctx context.Context, gen uint64) {
	l.mu.Lock()
	ended := gen == l.gen && l.down.Load()
	if ended {
		l.gen++
		// A late failure from this outage may have extended the cooldown while this call was in flight.
		// The outage is over, so the breaker closes with it, or the gauge would read 1 while requests are turned away.
		l.openUntil = time.Time{}
		l.down.Store(false)
		redisAvailable.Set(1)
	}
	l.mu.Unlock()
	if ended {
		log.FromContext(ctx).Info("Redis rate limit store answered again; the shared budget is in force")
	}
}
