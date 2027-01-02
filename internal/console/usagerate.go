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
	// silence is how many seconds without an answer are more than two missed scrapes and the stop of a replica, whose grace is 30.
	silence = 40.0

	admittedMetric = "gpuaas_gateway_rate_admitted_total"
	startMetric    = "process_start_time_seconds"
	sharedMetric   = "gpuaas_gateway_ratelimit_redis_available"
	aloneMetric    = "gpuaas_gateway_ratelimit_degraded_decisions_total"
	// Prometheus writes this one itself at each try, also at one that failed, and ends it with the replica.
	triedMetric = "up"
)

// scrape is what one replica of the gateway said at one moment, in seconds as Prometheus gives them.
type scrape struct {
	at, started float64
	// admitted is the tenant's requests the limit let through since the process started, and counted whether it has such a count yet.
	admitted float64
	counted  bool
	// counts is whether the gateway counts such requests at all, which one from before the counter does not.
	counts bool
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
	replicas, newest, silent, err := s.gatewayScrapes(ctx, tenant, now)
	if err != nil {
		return nil, err
	}
	// The window ends at the newest scrape, because the time since then would count as time without a request.
	out := rateOf(replicas, newest-rateWindow.Seconds())
	if silent {
		// What such a replica let through since its last answer is not known, and a count that stands still would pass for no requests.
		out.PerMinute = nil
	}
	return &out, nil
}

func seconds(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

// rateScrapes asks for the samples themselves and not for a rate.
// PromQL's rate compares samples inside the window alone and its functions see one series at a time, so a restart or a first request beside it goes uncounted.
// One question for all the metrics gives them from the same scrapes.
//
// The tenant's name passed tenantName, so it is no pattern and cannot end the label's value, and the empty one is for the metrics without a tenant.
// Another installation in the same Prometheus can have a tenant of this name, so the console's own gateway namespace is asked alone.
func rateScrapes(namespace, tenant string) string {
	return fmt.Sprintf(`{__name__=~"%s",namespace="%s",tenant=~"%s|"}[%ds]`,
		strings.Join([]string{admittedMetric, startMetric, sharedMetric, aloneMetric, triedMetric}, "|"), namespace, tenant, int((rateWindow+rateLookback)/time.Second))
}

// gatewayScrapes is the recent scrapes of each replica, oldest first, the time of the newest, and whether a gateway that should answer now does not.
func (s *Server) gatewayScrapes(ctx context.Context, tenant string, now time.Time) (replicas [][]scrape, newest float64, silent bool, err error) {
	var answer prometheusMatrix
	err = s.readWhole(ctx, incident.Endpoint{URL: s.cfg.PrometheusURL}, prometheusQueryPath, url.Values{
		"query": {rateScrapes(s.cfg.Evidence.GatewayNamespace, tenant)}, "time": {strconv.FormatFloat(seconds(now), 'f', 3, 64)},
	}, &answer)
	if err != nil {
		return nil, 0, false, err
	}
	if answer.Status != prometheusSuccess || answer.Data == nil || answer.Data.ResultType != "matrix" {
		return nil, 0, false, errNotPrometheus
	}
	byReplica := map[string]map[float64]*scrape{}
	tried, jobOf := map[string][]float64{}, map[string]string{}
	for _, series := range answer.Data.Result {
		// What is left of the labels is the scraped process, which its metrics have in common.
		own := maps.Clone(series.Metric)
		name := own["__name__"]
		for _, label := range []string{"__name__", "tenant", "policy"} {
			delete(own, label)
		}
		key := fmt.Sprint(own) // A map is printed in the order of its keys.
		jobOf[key] = own["job"]
		if byReplica[key] == nil {
			byReplica[key] = map[float64]*scrape{}
		}
		for _, sample := range series.Values {
			var at float64
			var text string
			if json.Unmarshal(sample[0], &at) != nil || json.Unmarshal(sample[1], &text) != nil {
				return nil, 0, false, errNotPrometheus
			}
			value, err := strconv.ParseFloat(text, 64)
			if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, 0, false, errNotPrometheus
			}
			if name == triedMetric {
				tried[key] = append(tried[key], at)
				continue
			}
			one := byReplica[key][at]
			if one == nil {
				one = &scrape{at: at, started: math.NaN(), shared: math.NaN()}
				byReplica[key][at] = one
			}
			switch {
			case name == admittedMetric && series.Metric["tenant"] == "":
				one.counts = true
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
	answered, gateways := map[string]float64{}, map[string]bool{}
	newest = math.Inf(-1)
	for key, byTime := range byReplica {
		var scrapes []scrape
		for _, at := range slices.Sorted(maps.Keys(byTime)) {
			// Every gateway has this gauge, and other programs of the namespace have a start time alone.
			// Without its start time a scrape cannot tell a restart, so it is as good as missed.
			if one := byTime[at]; !math.IsNaN(one.shared) && !math.IsNaN(one.started) {
				scrapes = append(scrapes, *one)
			}
		}
		if len(scrapes) > 0 {
			replicas = append(replicas, scrapes)
			answered[key], gateways[jobOf[key]] = scrapes[len(scrapes)-1].at, true
			newest = max(newest, answered[key])
		}
	}
	// Prometheus itself can have stopped, and then it tried nobody either.
	return replicas, newest, newest < seconds(now)-silence || stopped(seconds(now), tried, answered, func(key string) bool { return gateways[jobOf[key]] }), nil
}

// stopped is whether a gateway that Prometheus still tries has not answered for long.
// One that is gone is tried no more, and what it let through is complete.
func stopped(now float64, tried map[string][]float64, answered map[string]float64, gateway func(key string) bool) bool {
	for key, tries := range tried {
		last, ok := answered[key]
		if !ok {
			last = slices.Min(tries)
		}
		if latest := slices.Max(tries); gateway(key) && latest > now-silence && latest-last > silence {
			return true
		}
	}
	return false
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
			// It can have answered requests for a while after its last scrape, and one that does not count them leaves no trace of it.
			last := scrapes[len(scrapes)-1]
			known = known && (last.counts || last.at <= from-silence)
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
			known = known && one.counts
			alone = alone || one.shared < 1 && !one.closed
		}
		// A process that restarted had a full bucket of its own too.
		for i := max(first, 1); i < len(scrapes); i++ {
			if again, _ := restarted(scrapes[i-1], scrapes[i]); again && scrapes[i].started > from {
				here++
			}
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
// It is not sure when the count was above 0 at the first scrape after from and nothing before says since when, or when a restart is in doubt.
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
				add(now.started, now.at, value)
			case now.at > from:
				sure = false
			}
			continue
		}
		before := scrapes[i-1]
		again, doubt := restarted(before, now)
		old := count(before)
		switch {
		case again:
			// All of the new process's count came after its start.
			add(max(before.at, now.started), now.at, value)
		case value < old:
			add(before.at, now.at, value)
		default:
			add(before.at, now.at, value-old)
		}
		// Were it the same process, the old count would be in the new one, and with no old count or a lower new one it cannot matter.
		if doubt && old > 0 && value >= old && now.at > from {
			sure = false
		}
	}
	return rise, max(rateWindow.Seconds(), scrapes[len(scrapes)-1].at-begin), sure
}

// restarted is whether the later scrape is of a new process, and whether that is in doubt.
// The count does not tell, because the new process can have reached the old one before its first scrape.
// A young process whose clock was corrected a little looks the same as one that was replaced soon after its start.
func restarted(before, now scrape) (again, doubt bool) {
	moved := math.Abs(now.started - before.started)
	again = moved > startMoves && now.started > before.at-clocksApart
	return again, again && moved <= clocksApart
}
