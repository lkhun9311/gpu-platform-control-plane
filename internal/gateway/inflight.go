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
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/redis/go-redis/v9"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// The tenant in-flight cap bounds how many of a tenant's requests are being served at once, across every replica.
//
// The token bucket bounds how fast a tenant may start requests, and says nothing about how many run at once.
// A tenant whose streams last a minute can hold sixty engine slots at one request a second.
// The cap is the admission the HA profile is registered on (docs/superpowers/specs/2026-12-12-gateway-ha-registration.md).
//
// Two stores implement it.
// The memory store counts in this process, so it is correct at one replica and multiplies the cap by N at N.
// The Redis store keeps one sorted set per tenant whose members are reservations named by a gateway-minted id, each
// scored by when its lease expires.
// A replica that dies without releasing leaves reservations that expire on their own, instead of a count that never
// comes back down.

// InflightLimits is the cap per tenant: Tenants for a named tenant, and Default for every other.
// Zero means no cap.
type InflightLimits struct {
	Default int
	Tenants map[string]int
}

// ParseInflightLimits reads "tenant=N,...,*=N", where * sets the default.
// An empty string is no cap at all.
// A tenant named twice, a negative cap, or an entry without "=" is refused, because a typo must stop the gateway
// rather than quietly leave a tenant uncapped.
func ParseInflightLimits(s string) (InflightLimits, error) {
	out := InflightLimits{Tenants: map[string]int{}}
	if strings.TrimSpace(s) == "" {
		return out, nil
	}
	seenDefault := false
	for part := range strings.SplitSeq(s, ",") {
		name, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			return InflightLimits{}, fmt.Errorf("in-flight cap entry %q is not tenant=N", part)
		}
		n, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil || n < 0 {
			return InflightLimits{}, fmt.Errorf("in-flight cap for %q is %q, not a whole number of requests", name, val)
		}
		if name == "*" {
			if seenDefault {
				return InflightLimits{}, errors.New("the default in-flight cap * is given twice")
			}
			seenDefault = true
			out.Default = n
			continue
		}
		if _, dup := out.Tenants[name]; dup {
			return InflightLimits{}, fmt.Errorf("the in-flight cap for tenant %q is given twice", name)
		}
		out.Tenants[name] = n
	}
	return out, nil
}

// For is tenant's cap, zero when it has none.
func (l InflightLimits) For(tenant string) int {
	if n, ok := l.Tenants[tenant]; ok {
		return n
	}
	return l.Default
}

// Enabled reports whether any tenant has a cap, which is what decides whether a store is built at all.
func (l InflightLimits) Enabled() bool {
	if l.Default > 0 {
		return true
	}
	for _, n := range l.Tenants {
		if n > 0 {
			return true
		}
	}
	return false
}

// inflightOutcome is what the store decided about one request.
type inflightOutcome int

const (
	// inflightAdmitted holds a reservation the caller must release.
	inflightAdmitted inflightOutcome = iota
	// inflightFull means the tenant already has its cap in flight.
	inflightFull
	// inflightRecovering means Redis lost its reservations and the store refuses until every live one could be re-asserted.
	inflightRecovering
)

// InflightLease is one admitted request's reservation.
type InflightLease interface {
	// Lost is closed once the reservation can no longer be shown to be held, and the request must then stop.
	// A nil channel is never closed, which is the memory store's answer: a process cannot lose its own count.
	Lost() <-chan struct{}
	// Release gives the reservation back; a second call does nothing.
	Release()
}

// InflightLimiter decides whether a tenant may start one more request.
// An error means the store could not decide, which the caller answers with 503 rather than serving uncounted.
type InflightLimiter interface {
	Acquire(ctx context.Context, tenant string, limit int) (InflightLease, inflightOutcome, time.Duration, error)
}

// noLease is the lease of a request no cap applies to.
type noLease struct{}

func (noLease) Lost() <-chan struct{} { return nil }
func (noLease) Release()              {}

// memoryInflight counts each tenant's requests in this process.
type memoryInflight struct {
	mu sync.Mutex
	n  map[string]int
}

func newMemoryInflight() *memoryInflight { return &memoryInflight{n: map[string]int{}} }

// Acquire never errors and never recovers, because nothing outside the process holds its count.
func (m *memoryInflight) Acquire(_ context.Context, tenant string, limit int) (InflightLease, inflightOutcome, time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.n[tenant] >= limit {
		return nil, inflightFull, 0, nil
	}
	m.n[tenant]++
	return &memoryLease{m: m, tenant: tenant}, inflightAdmitted, 0, nil
}

type memoryLease struct {
	m      *memoryInflight
	tenant string
	once   sync.Once
}

func (l *memoryLease) Lost() <-chan struct{} { return nil }

func (l *memoryLease) Release() {
	l.once.Do(func() {
		l.m.mu.Lock()
		defer l.m.mu.Unlock()
		l.m.n[l.tenant]--
		if l.m.n[l.tenant] <= 0 {
			delete(l.m.n, l.tenant)
		}
	})
}

const (
	// DefaultInflightKeyPrefix is apart from the token bucket's prefix, so no tenant name can make one key read as the other.
	DefaultInflightKeyPrefix = "gpuaas:gateway:inflight:v1:"
	// DefaultInflightLeaseTTL is how long a reservation outlives its holder's last renewal.
	// It bounds how long a dead replica's reservations keep their slots, and how long a Redis restart refuses requests.
	DefaultInflightLeaseTTL = 10 * time.Second
)

// RedisInflightConfig is the Redis in-flight store, built from the rate limit store's connection settings.
//
// The recovery hold detects lost data only when Redis loses all of it at once, which it notices by the hold key
// being missing.
// A Redis that restores a snapshot, or evicts some keys under memory pressure, can keep the hold key while losing
// reservations, and the store would then admit over the cap without refusing first.
// So the Redis must run with no persistence (save "" and appendonly no) and maxmemory-policy noeviction;
// CheckServer refuses a Redis that says otherwise.
type RedisInflightConfig struct {
	Addr      string
	Password  string
	KeyPrefix string
	// Timeout bounds one call, and is also the margin by which a holder stops before Redis would expire its lease.
	Timeout  time.Duration
	LeaseTTL time.Duration
	// TLS, when set, is how every connection is made; nil speaks plaintext.
	TLS *tls.Config
}

// Validate refuses a lease the renewal cadence could not keep alive.
// A renewal runs every third of the TTL and a holder stops one Timeout before its lease could expire, so a TTL of
// four Timeouts or less leaves no renewal that could land in time.
func (c RedisInflightConfig) Validate() error {
	if c.Addr == "" {
		return errors.New("the redis in-flight store needs an address")
	}
	if c.KeyPrefix == "" {
		return errors.New("the redis in-flight store needs a key prefix")
	}
	if c.Timeout <= 0 {
		return fmt.Errorf("the redis in-flight timeout must be above zero, got %s", c.Timeout)
	}
	if c.LeaseTTL < time.Second || c.LeaseTTL <= 4*c.Timeout {
		return fmt.Errorf("the in-flight lease TTL %s must be at least 1s and above four call timeouts (%s)", c.LeaseTTL, 4*c.Timeout)
	}
	return nil
}

// inflightTTLMismatch is what both scripts answer when the lease TTL recorded in Redis is not the caller's.
// Every replica must use one TTL: the recovery hold is as long as the TTL of whichever replica found Redis empty, so a
// replica with a longer TTL could still be waiting to re-assert its leases when a shorter hold ended.
const inflightTTLMismatch = -3

// ttlFenceLua records the lease TTL the first caller after Redis started used, and refuses any other.
// The record never expires, like the hold key, so it is lost only with everything else.
const ttlFenceLua = `
local fixed = redis.call('GET', KEYS[3])
if fixed == false then
  redis.call('SET', KEYS[3], ARGV[TTL])
elseif fixed ~= ARGV[TTL] then
  return MISMATCH
end
`

// expireByLongestLua sets the set's expiry from its latest reservation rather than from this caller's TTL.
// So a call can never shorten the life of the set under a reservation that outlives it.
const expireByLongestLua = `
local top = redis.call('ZRANGE', KEYS[1], -1, -1, 'WITHSCORES')
redis.call('PEXPIREAT', KEYS[1], math.ceil(tonumber(top[2]) / 1000) + 1000)
`

// acquireScript reserves one slot, or says why not, in one step no other command can interleave with.
//
// KEYS[1] is the tenant's sorted set, KEYS[2] the hold key and KEYS[3] the TTL record; ARGV[1] is the reservation
// id, ARGV[2] the cap and ARGV[3] the lease TTL in microseconds.
// It returns {1, n} admitted with n now held, {0, n} full, {-1, wait} recovering, {-2, 0} for an id already held,
// and {-3, recorded} when Redis records another lease TTL.
//
// The hold key is what makes a Redis that lost its data refuse instead of over-admit.
// It never expires, so it is missing only on a Redis that has never been used or has lost everything.
// Either way the reservations of requests still running may be gone, so the store refuses new ones for one TTL.
// Within that TTL every live holder either re-asserts its lease (renewScript) or reaches its own deadline and stops.
// Expired reservations are removed before counting, so a dead replica's slots come back after one TTL.
// Numbers are formatted with %.0f because Redis would otherwise pass a microsecond timestamp as 1.7e+15.
var acquireScript = redis.NewScript(strings.NewReplacer("TTL", "3", "MISMATCH", "{-3, tonumber(fixed)}").Replace(ttlFenceLua) + `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])
local ttl = tonumber(ARGV[3])
local hold = tonumber(redis.call('GET', KEYS[2]))
if hold == nil then
  hold = now + ttl
  redis.call('SET', KEYS[2], string.format('%.0f', hold))
end
if now < hold then
  return {-1, hold - now}
end
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', string.format('%.0f', now))
if redis.call('ZSCORE', KEYS[1], ARGV[1]) then
  return {-2, 0}
end
local n = redis.call('ZCARD', KEYS[1])
if n >= tonumber(ARGV[2]) then
  return {0, n}
end
redis.call('ZADD', KEYS[1], string.format('%.0f', now + ttl), ARGV[1])
` + expireByLongestLua + `
return {1, n + 1}
`)

// renewScript extends a held reservation, or reports it lost.
//
// KEYS and ARGV[1] are acquireScript's; ARGV[2] is the lease TTL in microseconds.
// It returns 1 when the reservation is held until now plus the TTL, 0 when it is not held, and -3 when Redis
// records another lease TTL.
// Outside a hold, a reservation that is missing or past its expiry is lost: its slot may already be someone else's.
// Inside a hold no new reservation is admitted, so re-adding a missing one cannot take a slot from anyone, and that
// is how the reservations a restarted Redis forgot come back.
var renewScript = redis.NewScript(strings.NewReplacer("TTL", "2", "MISMATCH", "-3").Replace(ttlFenceLua) + `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])
local ttl = tonumber(ARGV[2])
local hold = tonumber(redis.call('GET', KEYS[2]))
if hold == nil then
  hold = now + ttl
  redis.call('SET', KEYS[2], string.format('%.0f', hold))
end
local score = tonumber(redis.call('ZSCORE', KEYS[1], ARGV[1]))
if (score == nil or score <= now) and now >= hold then
  return 0
end
redis.call('ZADD', KEYS[1], string.format('%.0f', now + ttl), ARGV[1])
` + expireByLongestLua + `
return 1
`)

// redisInflight is the in-flight store every replica shares.
// It has no local fallback: a replica that cannot reach Redis refuses, because counting on its own would let N
// replicas admit N times the cap, which is what the store exists to prevent.
type redisInflight struct {
	client  *redis.Client
	prefix  string
	timeout time.Duration
	ttl     time.Duration

	// late is the reservations of failed acquires still to be removed, and cleaning whether removeLate is running.
	lateMu   sync.Mutex
	late     []lateReservation
	cleaning bool
}

func newRedisInflight(cfg RedisInflightConfig) (*redisInflight, error) {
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
		// No retries: a reservation whose reply was lost may be held already, and a second run would hold another.
		MaxRetries:            -1,
		DialerRetries:         1,
		PoolTimeout:           cfg.Timeout,
		ContextTimeoutEnabled: true,
	})
	return &redisInflight{client: client, prefix: cfg.KeyPrefix, timeout: cfg.Timeout, ttl: cfg.LeaseTTL}, nil
}

// Close releases the connection pool.
func (r *redisInflight) Close() error { return r.client.Close() }

func (r *redisInflight) keys(tenant string) []string {
	return []string{r.prefix + "t:" + tenant, r.prefix + "hold", r.prefix + "ttl"}
}

// CheckServer refuses a Redis whose configuration would let the recovery hold miss lost data, and a Redis that
// records another lease TTL than this replica's.
// What it cannot read it returns as a warning rather than an error.
// Redis may not be up yet when a gateway starts, and a managed Redis may refuse CONFIG; the caller says so loudly and
// starts, since every request is still refused while Redis does not answer.
func (r *redisInflight) CheckServer(ctx context.Context) (warning string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*r.timeout)
	defer cancel()
	want := map[string]string{"maxmemory-policy": "noeviction", "appendonly": "no", "save": ""}
	var unread []string
	for _, name := range []string{"maxmemory-policy", "appendonly", "save"} {
		got, cerr := r.client.ConfigGet(ctx, name).Result()
		v, ok := got[name]
		if cerr != nil || !ok {
			unread = append(unread, name)
			continue
		}
		if v != want[name] {
			return "", fmt.Errorf("the redis in-flight store needs %s %q, and Redis has %q: "+
				"a Redis that restores or evicts part of its data can keep the hold key and lose reservations", name, want[name], v)
		}
	}
	fixed, gerr := r.client.Get(ctx, r.prefix+"ttl").Result()
	switch {
	case errors.Is(gerr, redis.Nil):
	case gerr != nil:
		unread = append(unread, "the recorded lease TTL")
	case fixed != strconv.FormatInt(r.ttl.Microseconds(), 10):
		return "", fmt.Errorf("redis records an in-flight lease TTL of %sus and this gateway's is %s; every replica must use one TTL",
			fixed, r.ttl)
	}
	if len(unread) > 0 {
		return fmt.Sprintf("could not read %s from Redis; the in-flight cap assumes no persistence, maxmemory-policy "+
			"noeviction and one lease TTL across replicas", strings.Join(unread, ", ")), nil
	}
	return "", nil
}

// Acquire reserves a slot under an id this replica mints, never the caller's X-Request-Id.
// A caller choosing the id could send one id on many requests and have them share one slot.
func (r *redisInflight) Acquire(ctx context.Context, tenant string, limit int) (InflightLease, inflightOutcome, time.Duration, error) {
	member := newRequestID()
	keys := r.keys(tenant)
	callCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	// Taken before the call, so the deadline it starts is no later than the expiry Redis writes from its own clock.
	sent := time.Now()
	res, err := acquireScript.Run(callCtx, r.client, keys, member, strconv.Itoa(limit),
		strconv.FormatInt(r.ttl.Microseconds(), 10)).Int64Slice()
	if err != nil {
		if mayHaveReserved(err) {
			r.takeBack(keys[0], member)
		}
		if ctx.Err() != nil {
			return nil, 0, 0, ctx.Err()
		}
		inflightRedisErrors.WithLabelValues("acquire").Inc()
		return nil, 0, 0, err
	}
	if len(res) != 2 {
		inflightRedisErrors.WithLabelValues("acquire").Inc()
		return nil, 0, 0, fmt.Errorf("in-flight acquire script returned %d values, want 2", len(res))
	}
	switch res[0] {
	case inflightTTLMismatch:
		inflightRedisErrors.WithLabelValues("acquire").Inc()
		return nil, 0, 0, fmt.Errorf("redis records an in-flight lease TTL of %dus and this gateway's is %s", res[1], r.ttl)
	case 1:
		l := &redisLease{r: r, key: keys, member: member, lost: make(chan struct{}), done: make(chan struct{}), exited: make(chan struct{})}
		go l.renew(log.FromContext(ctx), sent.Add(r.ttl-r.timeout))
		return l, inflightAdmitted, 0, nil
	case 0:
		return nil, inflightFull, 0, nil
	case -1:
		return nil, inflightRecovering, time.Duration(res[1]) * time.Microsecond, nil
	}
	inflightRedisErrors.WithLabelValues("acquire").Inc()
	return nil, 0, 0, fmt.Errorf("in-flight acquire script answered %d", res[0])
}

// mayHaveReserved reports whether a failed acquire could still have run in Redis.
//
// It could not when no connection was had to send it on: a dial error, ErrPoolTimeout, or the context's error by itself, which is the end of the wait for a connection.
// A deadline that ends a call already on the wire is a context error too, and carries the socket's own.
// A handshake that timed out looks like that as well, and is looked for in vain.
//
// An error Redis answered with says that it refused the call, unless the script raised it.
// Redis keeps what a script wrote before it failed, so that one may have reserved.
func mayHaveReserved(err error) bool {
	if refused, ok := errors.AsType[redis.Error](err); ok {
		return strings.Contains(refused.Error(), "@user_script") && !refusesFirstWrite(refused)
	}
	if op, ok := errors.AsType[*net.OpError](err); ok {
		return op.Op != "dial"
	}
	return !errors.Is(err, redis.ErrPoolTimeout) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// refusesFirstWrite reports whether err is one Redis gives a script only before it has written anything.
// It lets a script that has written finish, whatever state the server is in by then.
func refusesFirstWrite(err error) bool {
	return slices.ContainsFunc([]string{"OOM", "READONLY", "NOREPLICAS", "MISCONF"}, func(code string) bool {
		return redis.HasErrorPrefix(err, code)
	})
}

const (
	// takeBackAttempts is how often a reservation of a failed acquire is looked for, one call timeout apart.
	// The first can find Redis still out of reach, or arrive before the acquire that is waiting in front of it.
	takeBackAttempts = 10
	// takeBackPending bounds the reservations waiting for that; one more is left to expire.
	takeBackPending = 1024
)

// lateReservation is one a failed acquire may have left in Redis.
type lateReservation struct {
	key, member string
	attempts    int
}

// takeBack has the reservation a failed acquire may have left removed, which no request is served under.
//
// Its reply was lost, so without this it would count against the tenant for one TTL and requests under the cap would be refused.
// The id was minted for that one acquire, so removing it can free no slot in use, and the cap still holds.
// If every attempt fails the reservation expires by itself, as a dead replica's does.
//
// One goroutine removes them all in one round trip at a time.
// A slow Redis fails many acquires at once, and a cleanup for each would take the connections that renewals of live leases need.
func (r *redisInflight) takeBack(key, member string) {
	r.lateMu.Lock()
	defer r.lateMu.Unlock()
	if len(r.late) >= takeBackPending {
		return
	}
	r.late = append(r.late, lateReservation{key: key, member: member})
	if !r.cleaning {
		r.cleaning = true
		go r.removeLate()
	}
}

// removeLate runs until no late reservation is left to look for.
func (r *redisInflight) removeLate() {
	for {
		r.lateMu.Lock()
		batch := r.late
		r.late = nil
		if len(batch) == 0 {
			r.cleaning = false
			r.lateMu.Unlock()
			return
		}
		r.lateMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
		pipe := r.client.Pipeline()
		removed := make([]*redis.IntCmd, len(batch))
		for i, l := range batch {
			removed[i] = pipe.ZRem(ctx, l.key, l.member)
		}
		_, err := pipe.Exec(ctx)
		cancel()

		again := batch[:0]
		for i, l := range batch {
			l.attempts++
			// Nothing removed is no proof there was nothing: the acquire may still be on its way.
			if (err != nil || removed[i].Val() == 0) && l.attempts < takeBackAttempts {
				again = append(again, l)
			}
		}
		if len(again) > 0 {
			r.lateMu.Lock()
			// Those that came meanwhile stay, because an older one has had its chances and is nearer to expiring.
			room := max(0, takeBackPending-len(r.late))
			r.late = append(r.late, again[:min(room, len(again))]...)
			r.lateMu.Unlock()
			time.Sleep(r.timeout)
		}
	}
}

// redisLease is one held reservation and the goroutine that keeps it.
type redisLease struct {
	r      *redisInflight
	key    []string
	member string
	// lost is closed when the holder must stop; done when the holder released; exited when renew has returned.
	lost, done, exited chan struct{}
	lostOnce, once     sync.Once
}

func (l *redisLease) Lost() <-chan struct{} { return l.lost }

// Release stops the renewals and then removes the reservation.
// It waits for renew to return first, so a renewal in flight during a hold cannot put back what was just removed.
// A failed removal is left to expire, which keeps the slot for one TTL and never frees one that is still used.
func (l *redisLease) Release() {
	l.once.Do(func() {
		close(l.done)
		<-l.exited
		ctx, cancel := context.WithTimeout(context.Background(), l.r.timeout)
		defer cancel()
		if err := l.r.client.ZRem(ctx, l.key[0], l.member).Err(); err != nil {
			inflightRedisErrors.WithLabelValues("release").Inc()
		}
	})
}

// renew keeps the reservation until the holder releases, and closes lost once it can no longer show it holds it.
//
// deadline is when Redis may expire the lease, less one call timeout, measured on this replica's clock from before
// the call that set it, so this replica always stops first.
// A failed renewal is retried at the next tick; only the deadline passing, or Redis saying the reservation is gone,
// ends the lease.
func (l *redisLease) renew(lg logr.Logger, deadline time.Time) {
	defer close(l.exited)
	every := l.r.ttl / 3
	timer := time.NewTimer(min(every, time.Until(deadline)))
	defer timer.Stop()
	for {
		select {
		case <-l.done:
			return
		case <-timer.C:
		}
		if !time.Now().Before(deadline) {
			l.lose(lg, "expired")
			return
		}
		sent := time.Now()
		// The call may not outlive the deadline, and a reply that lands after it extends nothing.
		// Redis may by then have handed the slot to someone else, so a late yes cannot show the lease was held throughout.
		ctx, cancel := context.WithDeadline(context.Background(), minTime(sent.Add(l.r.timeout), deadline))
		ok, err := renewScript.Run(ctx, l.r.client, l.key, l.member, strconv.FormatInt(l.r.ttl.Microseconds(), 10)).Int64()
		cancel()
		switch {
		case !time.Now().Before(deadline):
			l.lose(lg, "expired")
			return
		case err != nil:
			inflightRedisErrors.WithLabelValues("renew").Inc()
		case ok == inflightTTLMismatch:
			l.lose(lg, "ttl_mismatch")
			return
		case ok != 1:
			l.lose(lg, "revoked")
			return
		default:
			deadline = sent.Add(l.r.ttl - l.r.timeout)
		}
		timer.Reset(max(0, min(every, time.Until(deadline))))
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (l *redisLease) lose(lg logr.Logger, reason string) {
	l.lostOnce.Do(func() {
		inflightLeasesLost.WithLabelValues(reason).Inc()
		lg.Info("in-flight reservation lost; ending the request it admitted", "reason", reason)
		close(l.lost)
	})
}
