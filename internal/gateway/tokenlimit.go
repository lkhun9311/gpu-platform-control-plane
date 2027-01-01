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
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// The token rate a tenant's policy sets, kept beside its request rate.
//
// A request's tokens are known only when it has ended, so the budget is asked before it is served and charged after.
// Both happen while the request holds its slot of maxOpenRequests, so at most that many requests can be let in on the same last token.

// codeTokenLimited refuses a request of a tenant whose token budget is not above zero.
const codeTokenLimited = "token_limited"

// TokenRate is the rate a tenant's policy sets, and which edit of which policy set it.
//
// A call can wait for the store after the policy was read, so an older rate can arrive after a newer one.
// The edit is what tells the two apart.
type TokenRate struct {
	// PerMinute is above zero when the tenant has a rate.
	PerMinute int32
	// Policy is the policy's UID, and Edit its generation, which the API server raises with each edit of the spec.
	Policy string
	Edit   int64
}

// follows reports whether r may replace old.
// Edits of two policies have no order, so the one asked with last is taken, and a policy that replaced another is not refused.
func (r TokenRate) follows(old TokenRate) bool {
	return r.Policy != old.Policy || r.Edit >= old.Edit
}

// TokenLimiter keeps every tenant's token budget, which holds one minute's tokens and may go below zero.
//
// It is a second interface beside RateLimiter because a request token is spent in one step, and these are two.
// Its rates are above zero.
type TokenLimiter interface {
	// Budget reports whether the tenant's budget is above zero, and how long until it is when it is not.
	// It spends nothing, and it is what puts an edited rate into force.
	// A rate from before the edit in force decides nothing: the question is answered at the rate in force.
	// An error means the store could not decide, which is answered 503 as for RateLimiter.
	Budget(ctx context.Context, tenant string, rate TokenRate) (left bool, wait time.Duration, err error)
	// Charge takes the tokens of a finished request, whatever that leaves.
	// An error means the budget every replica shares did not get them.
	Charge(ctx context.Context, tenant string, rate TokenRate, tokens int64) error
}

// maxTokenWait bounds a wait, so that a debt no tenant can pay back does not overflow a time.Duration.
const maxTokenWait = 1_000_000_000 * time.Second

// tokenBudget is one tenant's budget in this process.
type tokenBudget struct {
	tokens float64
	at     time.Time
	rate   TokenRate
	// used is when a call last came for it, which a sweep's own refill does not move.
	used time.Time
}

// refill adds what the time since the last call earned at the rate that was in force over it.
func (b *tokenBudget) refill(now time.Time) {
	if now.After(b.at) {
		b.tokens = min(float64(b.rate.PerMinute), b.tokens+now.Sub(b.at).Minutes()*float64(b.rate.PerMinute))
		b.at = now
	}
}

// tokenBudgets is the TokenLimiter of one process.
//
// golang.org/x/time/rate keeps the request buckets but cannot keep these: it refuses to take more than its burst, and a charge has to be taken whatever it is.
type tokenBudgets struct {
	// mu guards budgets and swept.
	mu      sync.Mutex
	budgets map[string]*tokenBudget
	swept   time.Time
	// now is the clock, a field so a test can move it.
	now func() time.Time
}

func newTokenBudgets() *tokenBudgets {
	return &tokenBudgets{budgets: map[string]*tokenBudget{}, now: time.Now}
}

// find returns the tenant's budget refilled until now; the caller holds mu.
// A tenant not seen before has a full minute, as a new request bucket is full.
func (t *tokenBudgets) find(tenant string, rate TokenRate) *tokenBudget {
	now := t.now()
	t.forgetPaid(now)
	b, ok := t.budgets[tenant]
	if !ok {
		b = &tokenBudget{tokens: float64(rate.PerMinute), at: now, rate: rate}
		t.budgets[tenant] = b
	}
	b.refill(now)
	b.used = now
	return b
}

// forgetPaid drops the budgets that are full again, for the reason and at the pace of bucketRegistry.forgetIdle; the caller holds mu.
// One that owes is kept however long its tenant stays away.
// One that was just used is kept too, because it holds the edit in force, and a call from before that edit may still be on its way.
func (t *tokenBudgets) forgetPaid(now time.Time) {
	if now.Sub(t.swept) < idleSweepEvery {
		return
	}
	t.swept = now
	for tenant, b := range t.budgets {
		if b.refill(now); b.tokens >= float64(b.rate.PerMinute) && now.Sub(b.used) >= idleSweepEvery {
			delete(t.budgets, tenant)
		}
	}
}

// Budget implements TokenLimiter; this store always decides.
func (t *tokenBudgets) Budget(_ context.Context, tenant string, rate TokenRate) (bool, time.Duration, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.find(tenant, rate)
	if rate.follows(b.rate) {
		b.rate, b.tokens = rate, min(b.tokens, float64(rate.PerMinute))
	}
	if b.tokens > 0 {
		return true, 0, nil
	}
	// One microsecond more, because a budget of exactly zero admits nobody.
	us := math.Floor(-b.tokens*60e6/float64(b.rate.PerMinute)) + 1
	return false, time.Duration(min(us, float64(maxTokenWait.Microseconds()))) * time.Microsecond, nil
}

// Charge implements TokenLimiter.
// It leaves the rate of a budget it finds alone, because only a question puts an edited rate into force.
func (t *tokenBudgets) Charge(_ context.Context, tenant string, rate TokenRate, tokens int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.find(tenant, rate).tokens -= float64(tokens)
	return nil
}

// tokenBudgetScript is tokenBudgets in one step that Redis runs to completion, on Redis's own clock, for the reasons tokenBucketScript gives.
//
// A call that asks writes only when it brings a newer edit or finds no key, so asking costs Redis a read.
// The edit is written also when its rate is the one in force, or an edit between the two could still come and pass for the newest.
// A call that charges keeps the stored rate and names one only for a key that has expired.
// The key expires once the debt is paid and the minute is full, and a missing key reads as full, so expiry forgives nothing.
// It stays a minute more, because it holds the edit in force, and a call from before that edit waits no longer than its timeout.
//
// KEYS[1] is the tenant's hash; ARGV[1] is the rate per minute and ARGV[2] the tokens to charge, or 0 to ask.
// ARGV[3] and ARGV[4] are the policy and the edit that set the rate, compared as TokenRate.follows does.
// It returns {1, 0} when the budget is above zero and {0, microseconds until it is} when it is not.
var tokenBudgetScript = redis.NewScript(`
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])
local asked = tonumber(ARGV[1])
local charge = tonumber(ARGV[2])
local policy = ARGV[3]
local edit = tonumber(ARGV[4])
local s = redis.call('HMGET', KEYS[1], 'tokens', 'ts', 'tpm', 'policy', 'edit')
local tokens = tonumber(s[1])
local ts = tonumber(s[2])
local tpm = tonumber(s[3])
local fresh = tokens == nil or ts == nil or tpm == nil
if fresh then
  tokens = asked
  ts = now
  tpm = asked
end
if now > ts then
  tokens = math.min(tpm, tokens + (now - ts) * tpm / 60000000)
  ts = now
end
local edited = charge == 0 and (fresh or s[4] ~= policy or tonumber(s[5]) < edit or (tonumber(s[5]) == edit and tpm ~= asked))
if edited then
  tpm = asked
  tokens = math.min(tokens, tpm)
end
tokens = tokens - charge
if charge > 0 and s[4] then
  policy = s[4]
  edit = tonumber(s[5])
end
if edited or charge > 0 then
  redis.call('HSET', KEYS[1], 'policy', policy, 'edit', string.format('%.0f', edit), 'tokens', string.format('%.17g', tokens), 'ts', string.format('%.17g', ts), 'tpm', tpm)
  redis.call('PEXPIRE', KEYS[1], string.format('%.0f', math.min(math.ceil((tpm - tokens) * 60000 / tpm) + 60000, 1e12)))
end
if tokens > 0 then
  return {1, 0}
end
return {0, math.min(math.floor(-tokens * 60000000 / tpm) + 1, 1e15)}
`)

// TokenKeyPrefix is what every token budget's key begins with when the request buckets' keys begin with prefix.
//
// A tenant may have any name, so a suffix on its request bucket's key could be another tenant's bucket.
// The word goes in front of the colon that ends the prefix instead, where no tenant's name reaches.
// A prefix without that colon has no such place, so RedisRateLimitConfig.Validate refuses it.
func TokenKeyPrefix(prefix string) string {
	return strings.TrimSuffix(prefix, ":") + ".tokens:"
}

// tokenKey is where a tenant's token budget is kept.
func tokenKey(prefix, tenant string) string {
	return TokenKeyPrefix(prefix) + tenant
}

// Budget implements TokenLimiter on the shared store, and by the failure policy while Redis cannot answer.
func (l *redisLimiter) Budget(ctx context.Context, tenant string, rate TokenRate) (bool, time.Duration, error) {
	res, err := l.runDecision(ctx, tokenBudgetScript, tokenKey(l.prefix, tenant), int64(rate.PerMinute), 0, rate.Policy, rate.Edit)
	switch {
	case err != nil:
		return false, 0, err
	case res != nil:
		return res[0] == 1, time.Duration(res[1]) * time.Microsecond, nil
	}
	redisDegraded.WithLabelValues(string(l.policy)).Inc()
	if l.policy == RedisFailureLocal {
		return l.localTokens.Budget(ctx, tenant, rate)
	}
	return false, 0, ErrRateLimitUnavailable
}

// Charge implements TokenLimiter on the shared store.
//
// It calls Redis also while the breaker is open, because what is not charged was served for free.
// The cost is one timeout at the end of a response, where no client waits for the next token.
// It does not move the breaker either way, so an outage begins and ends with a decision, as the gauge says.
// It is not tried again, because a call that timed out may have been charged.
//
// Under the local policy this replica's own budget decides from a failure until Redis has answered a decision.
// So it is charged for the whole of that time, also when Redis took the charge, and a charge Redis did not take goes there at any time.
// Each budget sees a request once.
// The replica's own keeps its debt when the outage ends, and pays it with time like any other, so a second outage soon after does not start with a full minute.
func (l *redisLimiter) Charge(ctx context.Context, tenant string, rate TokenRate, tokens int64) error {
	callCtx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	start := time.Now()
	err := tokenBudgetScript.Run(callCtx, l.client, []string{tokenKey(l.prefix, tenant)}, int64(rate.PerMinute), tokens, rate.Policy, rate.Edit).Err()
	redisSeconds.Observe(time.Since(start).Seconds())
	if err != nil {
		redisErrors.Inc()
	}
	// down is read after the call, so an outage that began during it counts.
	// It is not the breaker's cooldown, because decisions are still local after that until Redis has answered one.
	if l.policy == RedisFailureLocal && (err != nil || l.down.Load()) {
		_ = l.localTokens.Charge(ctx, tenant, rate, tokens)
	}
	return err
}

// errNoTokenStore is why a tenant with a token rate is refused by a Server nobody finished building.
var errNoTokenStore = errors.New("no store was installed to count tokens on")

// holdToTokenRate lets the request through while its tenant's token budget is above zero, or answers the refusal and returns false.
//
// It is asked last, after the slot is taken.
// Asked any earlier, requests could pass it, wait their turn for a slot, and overshoot by more than the slots there are.
func (s *Server) holdToTokenRate(rs *requestSpan, w http.ResponseWriter, tenant, model string, rate TokenRate) bool {
	if rate.PerMinute <= 0 {
		return true
	}
	st := rs.child(spanTokenLimit, "token_limit")
	var (
		left bool
		wait time.Duration
		err  = errNoTokenStore
	)
	if s.tokens != nil {
		left, wait, err = s.tokens.Budget(st.ctx, tenant, rate)
	}
	st.span.SetAttributes(attribute.Bool("ratelimit.allowed", left))
	st.endWith(err)
	switch {
	case err != nil:
		tokenDecisions.WithLabelValues(tenant, "unavailable").Inc()
		log.FromContext(rs.ctx).Error(err, "token rate could not be decided; refusing")
		w.Header().Set("Retry-After", "1")
		requests.WithLabelValues(tenant, model, strconv.Itoa(http.StatusServiceUnavailable)).Inc()
		writeJSONErrorCode(w, http.StatusServiceUnavailable, codeRateLimitUnavailable,
			"the shared rate limit store is unavailable and this gateway refuses rather than serving unmetered")
		return false
	case !left:
		tokenDecisions.WithLabelValues(tenant, "exhausted").Inc()
		// Rounded up and with nothing added at random, unlike retryAfterSeconds.
		// That spread keeps clients from returning together for one token, and here the first ones back are all let in, up to the open-request cap.
		w.Header().Set("Retry-After", strconv.FormatInt(int64(math.Ceil(wait.Seconds())), 10))
		requests.WithLabelValues(tenant, model, strconv.Itoa(http.StatusTooManyRequests)).Inc()
		writeJSONErrorCode(w, http.StatusTooManyRequests, codeTokenLimited,
			"the tenant has used the tokens its policy allows per minute")
		return false
	}
	tokenDecisions.WithLabelValues(tenant, "admitted").Inc()
	return true
}

// metered is the trace to read the response with: the ledger's own, or one that only counts when a token rate needs the count and no ledger is kept.
// That one has no ledger, so it must not be finished.
func (u *usageTrace) metered(perMinute int32) *usageTrace {
	if u == nil && perMinute > 0 {
		return &usageTrace{}
	}
	return u
}

// tokenRateNow is the rate the tenant's policy sets at this moment, zero when it sets none, or known when no policy can be read.
//
// A request can wait in admission while its policy is edited, and asking the budget puts the rate it names into force.
// Under the rate it arrived with, a request from before the edit would undo the edit for its whole tenant.
// An unreadable policy is not one without a rate, so it lifts no limit.
func (s *Server) tokenRateNow(ctx context.Context, tenant string, known TokenRate) TokenRate {
	policy, err := s.policyForTenant(ctx, tenant)
	if err != nil {
		return known
	}
	return tokenRateOf(policy)
}

// tokenRateOf is the rate a policy sets and the edit that set it.
func tokenRateOf(policy *platformv1.GPUQuotaPolicy) TokenRate {
	return TokenRate{PerMinute: policy.Spec.TokensPerMinute, Policy: string(policy.UID), Edit: policy.Generation}
}

// chargeTokens charges the request that just ended with the engine's count, the one its usage row holds.
//
// rate is the one the request was let in under, and zero a minute charges nothing, because such a request was never asked about.
//
// It must run before the request's slot is given back, which is what bounds the overshoot.
// A request that no backend was asked for is charged nothing.
// Neither is one the engine gave no count for: its usage row holds no tokens, and a guess would be a charge the tenant cannot find on any row.
// The client may have left, and its tokens were served all the same, so its context does not end the charge.
func (s *Server) chargeTokens(ctx context.Context, u *usageTrace, tenant string, rate TokenRate) {
	if rate.PerMinute <= 0 || s.tokens == nil || u == nil || !u.forwarded {
		return
	}
	r := u.meter.Reading()
	result := "no_count"
	if r.Accuracy == usage.AccuracyEngineFinal || r.Accuracy == usage.AccuracyEnginePartial {
		result = "charged"
		// A count of nothing is charged already, and the store reads zero as a question.
		if tokens := r.InputTokens + r.OutputTokens; tokens > 0 {
			ctx := context.WithoutCancel(ctx)
			// A store that has forgotten a full budget makes a new one at the rate a charge names, and the rate from before an edit would give it the old minute.
			// A rate that was removed meanwhile leaves the debt of a request let in under it.
			if now := s.tokenRateNow(ctx, tenant, rate); now.PerMinute > 0 {
				rate = now
			}
			if err := s.tokens.Charge(ctx, tenant, rate, tokens); err != nil {
				result = "lost"
				log.FromContext(ctx).Error(err, "the shared token budget was not charged for a served request", "tokens", tokens)
			}
		}
	}
	tokenCharges.WithLabelValues(tenant, result).Inc()
}
