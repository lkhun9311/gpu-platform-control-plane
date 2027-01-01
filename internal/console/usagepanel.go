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

package console

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

// rateWindow is what the request rate is averaged over: eight scrapes at the gateway's 15 seconds, so that one missed scrape leaves a figure.
const rateWindow = 2 * time.Minute

// panelPart is one source's share of the panel, so that one source that is down takes nothing else with it.
type panelPart[T any] struct {
	Source opsSource `json:"source"`
	// Value is nil when the source did not answer.
	Value *T `json:"value"`
}

type panelLimits struct {
	State             string  `json:"state"`
	GPULimit          *int64  `json:"gpuLimit"`
	GPUsUsed          *int64  `json:"gpusUsed"`
	RequestsPerMinute *int64  `json:"requestsPerMinute"`
	Burst             *int64  `json:"burst"`
	MaxOutputTokens   *int64  `json:"maxOutputTokens"`
	MaxOpenRequests   *int64  `json:"maxOpenRequests"`
	Message           *string `json:"message"`
}

type panelRate struct {
	// PerMinute is nil when the gateway has no series of the tenant, which is not the same as no requests.
	PerMinute     *float64 `json:"perMinute"`
	WindowSeconds int      `json:"windowSeconds"`
	// CountedApart says that gateway replicas each allowed the whole limit within the window, so the sum over them is not held to one limit.
	CountedApart bool `json:"countedApart"`
}

type panelBudget struct {
	// MonthlyUSD is text, because a JSON number is a double to a browser, and nil when no budget is set.
	MonthlyUSD *string `json:"monthlyUsd"`
}

type panelCharged struct {
	// ChargedUSD is nil until the month has a final invoice.
	ChargedUSD *string `json:"chargedUsd"`
	Invoices   int64   `json:"invoices"`
	// NotCounted is how many invoices touch the month and have no final amount in it.
	NotCounted int64      `json:"notCounted"`
	Through    *time.Time `json:"through"`
}

type panelCache struct {
	ReportingRows int64 `json:"reportingRows"`
	SilentRows    int64 `json:"silentRows"`
	// InputTokens and CachedTokens are of the reporting rows, and nil when there is none.
	InputTokens  *int64 `json:"inputTokens"`
	CachedTokens *int64 `json:"cachedTokens"`
}

type panelTokens struct {
	Requests     int64      `json:"requests"`
	InputTokens  int64      `json:"inputTokens"`
	OutputTokens int64      `json:"outputTokens"`
	Cache        panelCache `json:"cache"`
}

type usagePanel struct {
	Tenant string `json:"tenant"`
	// From and To are the calendar month in UTC that the budget, the charge and the tokens are of.
	From    time.Time               `json:"from"`
	To      time.Time               `json:"to"`
	Limits  panelPart[panelLimits]  `json:"limits"`
	Rate    panelPart[panelRate]    `json:"requestRate"`
	Budget  panelPart[panelBudget]  `json:"budget"`
	Charged panelPart[panelCharged] `json:"charged"`
	Tokens  panelPart[panelTokens]  `json:"tokens"`
}

var errNotThisTenant = errors.New("the answer is not about this tenant")

// Error lets a fault of one source be told apart from that source's other errors.
func (f *fault) Error() string { return f.message }

// partOf runs one source's read.
// A refusal to the person is the whole answer's, because it is about who asks and not about a source.
func partOf[T any](name string, read func() (*T, error)) (panelPart[T], *fault) {
	value, err := read()
	var refused *fault
	switch {
	case err == nil:
		return panelPart[T]{answered(""), value}, nil
	case errors.As(err, &refused) && (refused.status == http.StatusUnauthorized || refused.status == http.StatusForbidden):
		return panelPart[T]{}, refused
	case refused != nil:
		return panelPart[T]{opsSource{incident.Missing, name + ": " + refused.message}, nil}, nil
	}
	return panelPart[T]{missing(name, err), nil}, nil
}

// usagePanel puts a tenant's limits, its month's budget and charge, and its tokens in one answer.
func (s *Server) usagePanel(ctx context.Context, sess session, _ caller, r *http.Request) (any, *fault) {
	if refused := noParams(r); refused != nil {
		return nil, refused
	}
	tenant := r.PathValue("tenant")
	now := s.now().UTC()
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	out := usagePanel{Tenant: tenant, From: from, To: from.AddDate(0, 1, 0)}
	// The charge and the tokens are asked for the same month, whose end is ahead, so nothing of it is left out.
	month := url.Values{"from": {out.From.Format(time.RFC3339)}, "to": {out.To.Format(time.RFC3339)}}
	own := func(rest string, q url.Values, into any) error {
		// A nil *fault in an error would not be nil.
		if refused := s.askControlAPI(ctx, sess, tenantsPath+"/"+tenant+rest, q, into); refused != nil {
			return refused
		}
		return nil
	}

	var refusals [3]*fault
	var wait sync.WaitGroup
	wait.Go(func() {
		out.Limits, refusals[0] = partOf("quota", func() (*panelLimits, error) {
			var limits panelLimits
			if err := own("/quota", nil, &limits); err != nil {
				return nil, err
			}
			return &limits, nil
		})
	})
	wait.Go(func() {
		out.Budget, refusals[1] = partOf("budget", func() (*panelBudget, error) {
			var b struct {
				Tenant     string
				MonthlyUSD *json.Number
			}
			if err := own("/budget", nil, &b); err != nil {
				return nil, err
			}
			if b.Tenant != tenant {
				return nil, errNotThisTenant
			}
			if b.MonthlyUSD == nil {
				return &panelBudget{}, nil
			}
			text := b.MonthlyUSD.String()
			return &panelBudget{&text}, nil
		})
	})
	wait.Go(func() {
		out.Tokens, refusals[2] = partOf("usage records", func() (*panelTokens, error) {
			var u struct {
				Tenant      string
				Totals      *struct{ Requests, InputTokens, OutputTokens int64 }
				CachedInput *panelCache
			}
			if err := own("/usage", month, &u); err != nil {
				return nil, err
			}
			if u.Tenant != tenant || u.Totals == nil || u.CachedInput == nil {
				return nil, errNotThisTenant
			}
			return &panelTokens{u.Totals.Requests, u.Totals.InputTokens, u.Totals.OutputTokens, *u.CachedInput}, nil
		})
	})
	// These two are asked with this server's own account, so a refusal there is the source's fault and not the person's.
	wait.Go(func() {
		out.Charged, _ = partOf(billingSource, func() (*panelCharged, error) {
			var c struct {
				Tenant string
				panelCharged
			}
			err := s.readWhole(ctx, s.cfg.Evidence.Billing, "/invoices/"+tenant+"/charged", month, &c)
			if err == nil && c.Tenant != tenant {
				err = errNotThisTenant
			}
			if err != nil {
				return nil, err
			}
			return &c.panelCharged, nil
		})
	})
	wait.Go(func() {
		out.Rate, _ = partOf("prometheus", func() (*panelRate, error) { return s.requestRate(ctx, tenant) })
	})
	wait.Wait()
	for _, refused := range refusals {
		if refused != nil {
			return nil, refused
		}
	}
	return out, nil
}

// requestRate is how many requests a minute the rate limit let through, counted when it did.
// The gateway's count of all requests would miss a stream that is still open and hold requests that never reached the limit.
// The tenant's name passed tenantName, so it cannot end the label's value.
// Another installation in the same Prometheus can have a tenant of this name, so the console's own gateway namespace is asked alone.
func (s *Server) requestRate(ctx context.Context, tenant string) (*panelRate, error) {
	out := panelRate{WindowSeconds: int(rateWindow / time.Second)}
	admitted, err := s.instant(ctx, rateQuery(s.cfg.Evidence.GatewayNamespace, tenant))
	if err != nil {
		return nil, err
	}
	if admitted != nil && !math.IsNaN(*admitted) {
		out.PerMinute = admitted
	}
	apart, err := s.instant(ctx, apartQuery(s.cfg.Evidence.GatewayNamespace))
	if err != nil {
		return nil, err
	}
	out.CountedApart = apart != nil
	return &out, nil
}

// rateQuery asks for the requests a minute of the window, over the replicas that were there in it.
//
// PromQL's rate compares samples inside the window alone, so it misses what came before the first of them.
// Each replica's count is compared with the one it had when the window began instead.
// A count that is seen to fall in the window has no such difference, and rate has to do for it.
// A restart can also pass unseen, when the new process reaches the old count before its first scrape, so then the count of the new process is taken whole.
// The start time tells the two apart, and it has to differ by more than the second by which a correction of the node's clock moves it.
//
// A tenant's first request creates its count, so a count that is younger than the window is taken whole.
// Young means that its replica was scraped before the window without it, or started inside the window or so shortly before it that no scrape had come.
// A replica that was only not scraped for a while keeps an old count, which is the traffic of its whole life.
func rateQuery(namespace, tenant string) string {
	return strings.NewReplacer("$ns", namespace, "$w", strconv.Itoa(int(rateWindow/time.Second))).Replace(strings.NewReplacer(
		"$count", `gpuaas_gateway_rate_admitted_total{namespace="$ns",tenant="`+tenant+`"}`, "$start", `process_start_time_seconds{namespace="$ns"}`).Replace(`60 * sum(` +
		`((last_over_time($count[$ws]) and ignoring(tenant) last_over_time($start[$ws]) - $start offset $ws > 1) unless resets($count[$ws]) > 0) / $w` +
		` or ((last_over_time($count[$ws]) - $count offset $ws >= 0) unless resets($count[$ws]) > 0) / $w` +
		` or (last_over_time($count[$ws]) unless $count offset $ws and ignoring(tenant)` +
		` (gpuaas_gateway_ratelimit_redis_available{namespace="$ns"} offset $ws or last_over_time($start[$ws]) > time() - 1.5 * $w)) / $w` +
		` or rate($count[$ws]))`))
}

// apartQuery has an answer when several replicas each allowed the whole limit in the window.
//
// The gauge is 0 on a replica that counts in its own memory, by its settings or while Redis is away.
// A replica that was replaced within the window had a bucket of its own too, so the window's replicas are counted and not only those of now.
// Redis can also be away between two scrapes, which the gauge misses and the count of requests decided without it does not.
// That count is compared with the one it had when the window began, as in rateQuery, and with its own first sample in the window when it had none then.
// On a replica that has just started that count may be above 0 at the first scrape, so there it is taken as it is.
// A replica whose policy is "closed" refuses while Redis is away and allows nothing of its own, and it has that count under this name from its start.
func apartQuery(namespace string) string {
	return strings.NewReplacer("$ns", namespace, "$w", strconv.Itoa(int(rateWindow/time.Second))).Replace(
		`count(min_over_time(gpuaas_gateway_ratelimit_redis_available{namespace="$ns"}[$ws])) > 1 and (` +
			`min(min_over_time(gpuaas_gateway_ratelimit_redis_available{namespace="$ns"}[$ws])` +
			` unless ignoring(policy) last_over_time(gpuaas_gateway_ratelimit_degraded_decisions_total{namespace="$ns",policy="closed"}[$ws])) < 1` +
			` or count(last_over_time(gpuaas_gateway_ratelimit_degraded_decisions_total{namespace="$ns",policy="local"}[$ws])` +
			` > gpuaas_gateway_ratelimit_degraded_decisions_total{namespace="$ns",policy="local"} offset $ws) > 0` +
			` or sum(increase(gpuaas_gateway_ratelimit_degraded_decisions_total{namespace="$ns",policy="local"}[$ws])) > 0` +
			` or sum(last_over_time(gpuaas_gateway_ratelimit_degraded_decisions_total{namespace="$ns",policy="local"}[$ws])` +
			` and ignoring(policy) last_over_time(process_start_time_seconds{namespace="$ns"}[$ws]) > time() - 1.5 * $w) > 0)`)
}

// instant is the one value a query has now, and nil when it has none.
func (s *Server) instant(ctx context.Context, query string) (*float64, error) {
	var answer struct {
		Status string
		Data   *struct {
			ResultType string
			Result     []struct{ Value [2]json.RawMessage }
		}
	}
	err := s.readWhole(ctx, incident.Endpoint{URL: s.cfg.PrometheusURL}, prometheusQueryPath, url.Values{"query": {query}}, &answer)
	if err != nil {
		return nil, err
	}
	if answer.Status != prometheusSuccess || answer.Data == nil || answer.Data.ResultType != "vector" || len(answer.Data.Result) > 1 {
		return nil, errNotPrometheus
	}
	if len(answer.Data.Result) == 0 {
		return nil, nil
	}
	value, err := strconv.ParseFloat(strings.Trim(string(answer.Data.Result[0].Value[1]), `"`), 64)
	if err != nil || math.IsInf(value, 0) {
		return nil, errNotPrometheus
	}
	return &value, nil
}
