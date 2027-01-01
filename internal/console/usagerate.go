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
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

const (
	// rateWindow is what the request rate is averaged over: eight scrapes at the gateway's 15 seconds, so that one missed scrape leaves a figure.
	rateWindow = 2 * time.Minute
	// rateLookback is how long before the window a count is still one to compare with, the five minutes Prometheus itself looks back.
	rateLookback = 5 * time.Minute

	// A node's clock can be corrected, which moves the start time of a process that did not restart.
	// A new process starts after the last scrape of the old one, give or take how far the two clocks are apart.
	startMoves  = 1.0
	clocksApart = 15.0

	admittedMetric = "gpuaas_gateway_rate_admitted_total"
	startMetric    = "process_start_time_seconds"
	sharedMetric   = "gpuaas_gateway_ratelimit_redis_available"
	aloneMetric    = "gpuaas_gateway_ratelimit_degraded_decisions_total"
)

// scrape is what one replica of the gateway said at one moment, in seconds as Prometheus gives them.
type scrape struct {
	at, started float64
	// admitted is the tenant's requests the limit let through since the process started, and counted whether it has such a count yet.
	admitted float64
	counted  bool
	// shared is 0 on a replica that counts in its own memory, by its settings or while Redis is away.
	shared float64
	// alone is how often the replica decided by itself because Redis was away.
	alone float64
	// closed is the policy to refuse while Redis is away, and such a replica allows nothing of its own.
	closed bool
}

// requestRate is how many requests a minute the rate limit let through, counted when it did.
// The gateway's count of all requests would miss a stream that is still open and hold requests that never reached the limit.
func (s *Server) requestRate(ctx context.Context, tenant string) (*panelRate, error) {
	now := s.now()
	replicas, err := s.gatewayScrapes(ctx, tenant, now)
	if err != nil {
		return nil, err
	}
	out := rateOf(replicas, float64(now.Add(-rateWindow).UnixMilli())/1000)
	return &out, nil
}

// rateScrapes asks for the samples themselves and not for a rate.
// PromQL's rate compares samples inside the window alone and its functions see one series at a time, so a restart or a first request beside it goes uncounted.
// One question for the four metrics gives them from the same scrapes.
//
// The tenant's name passed tenantName, so it is no pattern and cannot end the label's value, and the empty one is for the metrics without a tenant.
// Another installation in the same Prometheus can have a tenant of this name, so the console's own gateway namespace is asked alone.
func rateScrapes(namespace, tenant string) string {
	return fmt.Sprintf(`{__name__=~"%s",namespace="%s",tenant=~"%s|"}[%ds]`,
		strings.Join([]string{admittedMetric, startMetric, sharedMetric, aloneMetric}, "|"), namespace, tenant, int((rateWindow+rateLookback)/time.Second))
}

// gatewayScrapes is the recent scrapes of each replica, oldest first.
func (s *Server) gatewayScrapes(ctx context.Context, tenant string, now time.Time) ([][]scrape, error) {
	var answer prometheusMatrix
	err := s.readWhole(ctx, incident.Endpoint{URL: s.cfg.PrometheusURL}, prometheusQueryPath, url.Values{
		"query": {rateScrapes(s.cfg.Evidence.GatewayNamespace, tenant)}, "time": {strconv.FormatFloat(float64(now.UnixMilli())/1000, 'f', 3, 64)},
	}, &answer)
	if err != nil {
		return nil, err
	}
	if answer.Status != prometheusSuccess || answer.Data == nil || answer.Data.ResultType != "matrix" {
		return nil, errNotPrometheus
	}
	byReplica := map[string]map[float64]*scrape{}
	for _, series := range answer.Data.Result {
		// What is left of the labels is the scraped process, which its metrics have in common.
		own := maps.Clone(series.Metric)
		name := own["__name__"]
		for _, label := range []string{"__name__", "tenant", "policy"} {
			delete(own, label)
		}
		key := fmt.Sprint(own) // A map is printed in the order of its keys.
		if byReplica[key] == nil {
			byReplica[key] = map[float64]*scrape{}
		}
		for _, sample := range series.Values {
			var at float64
			var text string
			if json.Unmarshal(sample[0], &at) != nil || json.Unmarshal(sample[1], &text) != nil {
				return nil, errNotPrometheus
			}
			value, err := strconv.ParseFloat(text, 64)
			if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, errNotPrometheus
			}
			one := byReplica[key][at]
			if one == nil {
				one = &scrape{at: at, started: math.NaN(), shared: math.NaN()}
				byReplica[key][at] = one
			}
			switch {
			case name == admittedMetric:
				one.admitted, one.counted = value, true
			case name == startMetric:
				one.started = value
			case name == sharedMetric:
				one.shared = value
			case name == aloneMetric && series.Metric["policy"] == "closed":
				one.closed = true
			case name == aloneMetric:
				one.alone += value
			}
		}
	}
	var out [][]scrape
	for _, byTime := range byReplica {
		var scrapes []scrape
		for _, at := range slices.Sorted(maps.Keys(byTime)) {
			// Every gateway has this gauge, and other programs of the namespace have a start time alone.
			if one := byTime[at]; !math.IsNaN(one.shared) {
				scrapes = append(scrapes, *one)
			}
		}
		if len(scrapes) > 0 {
			out = append(out, scrapes)
		}
	}
	return out, nil
}

// rateOf is the tenant's requests a minute over the replicas that were scraped after from, and whether several of them each allowed the whole limit.
func rateOf(replicas [][]scrape, from float64) panelRate {
	out := panelRate{WindowSeconds: int(rateWindow / time.Second)}
	perMinute, counted, known := 0.0, false, true
	here, alone := 0, false
	for _, scrapes := range replicas {
		first, _ := slices.BinarySearchFunc(scrapes, from, func(one scrape, from float64) int {
			if one.at <= from {
				return -1
			}
			return 1
		})
		inside := scrapes[first:]
		if len(inside) == 0 {
			continue
		}
		requests, seconds, sure := grown(scrapes, func(one scrape) float64 { return one.admitted }, from)
		perMinute += 60 * requests / seconds
		known = known && sure
		// A replica that was replaced within the window had a bucket of its own too, so the window's replicas are counted and not only those of now.
		here++
		// Redis can also be away between two scrapes, which the gauge misses and the count of decisions does not.
		decided, _, sure := grown(scrapes, func(one scrape) float64 { return one.alone }, from)
		alone = alone || decided > 0 || !sure
		for _, one := range inside {
			counted = counted || one.counted
			alone = alone || one.shared < 1 && !one.closed
		}
	}
	if counted && known {
		out.PerMinute = &perMinute
	}
	out.CountedApart = here > 1 && alone
	return out
}

// grown is by how much a count that starts at 0 with its process rose after from, and the seconds it took, which are the window's or more.
//
// The count is followed from one known point to the next, and a point is a scrape or the start of a process.
// A rise is known to lie between two points and not where, so the first one can begin before from, and then the seconds begin there too.
// It is not sure when the count was above 0 at the first scrape after from and nothing before says since when.
func grown(scrapes []scrape, count func(scrape) float64, from float64) (rise, seconds float64, sure bool) {
	begin, sure := from, true
	add := func(since, until, more float64) {
		if until > from && more > 0 {
			begin = min(begin, since)
			rise += more
		}
	}
	for i, now := range scrapes {
		value := count(now)
		if i == 0 {
			switch young := now.started > from-rateLookback.Seconds(); {
			case young || value == 0:
				add(min(now.started, now.at), now.at, value)
			case now.at > from:
				sure = false
			}
			continue
		}
		before := scrapes[i-1]
		// The new process can have reached the old count before its first scrape, so a count that did not fall proves nothing.
		restarted := math.Abs(now.started-before.started) > startMoves && now.started > before.at-clocksApart
		if restarted || value < count(before) {
			add(before.at, now.at, value)
		} else {
			add(before.at, now.at, value-count(before))
		}
	}
	return rise, max(rateWindow.Seconds(), scrapes[len(scrapes)-1].at-begin), sure
}
