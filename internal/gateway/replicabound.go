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
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// The replica bound limits the completion requests one gateway process holds at once.
//
// Every request a replica has accepted keeps a goroutine, its connection buffers and, once read, its body until it ends.
// Nothing limited how many a replica held, so under overload its memory grew with the queue and the kernel killed it (issue #1154).
// The rate limit does not bound this: it counts arrivals per minute, and a request that arrives inside the rate can stay for minutes.
// The tenant in-flight cap does not either: it is taken after the body is read and placement is settled, and it is off by default.
//
// The slot is taken on entry, before the key is looked up or a byte of the body is read, so a refusal costs one small answer.
const (
	// codeReplicaFull refuses a request that arrived while the replica held its bound.
	codeReplicaFull = "replica_full"
	// codeReplicaTenantFull refuses one whose tenant already holds its share, so one tenant cannot take every slot.
	codeReplicaTenantFull = "replica_tenant_full"
)

// ReplicaLimits bounds the completion requests one replica holds at once, in total and for one tenant.
// Zero means no bound.
type ReplicaLimits struct {
	Requests       int
	TenantRequests int
}

// Validate refuses limits that would bound nothing or refuse everything by mistake.
func (l ReplicaLimits) Validate() error {
	switch {
	case l.Requests < 0 || l.TenantRequests < 0:
		return fmt.Errorf("a replica limit cannot be below zero, got requests=%d tenant-requests=%d", l.Requests, l.TenantRequests)
	case l.TenantRequests > 0 && l.Requests == 0:
		return fmt.Errorf("a tenant's share of %d needs a replica bound to be a share of", l.TenantRequests)
	case l.TenantRequests > l.Requests:
		return fmt.Errorf("a tenant's share cannot exceed the replica bound, got %d of %d", l.TenantRequests, l.Requests)
	}
	return nil
}

var (
	// replicaRequests is read by the overload ramp, which could not tell a queue from a leak without it.
	replicaRequests = promauto.With(metrics.Registry).NewGauge(prometheus.GaugeOpts{
		Name: metricPrefix + "replica_requests",
		Help: "Completion requests this replica has accepted and not finished, uploads still arriving included.",
	})
	// replicaRequestsPeak keeps the highest count, because a scrape every few seconds misses a queue that forms and drains between two readings.
	replicaRequestsPeak = promauto.With(metrics.Registry).NewGauge(prometheus.GaugeOpts{
		Name: metricPrefix + "replica_requests_peak",
		Help: "The most completion requests this replica has held at once since it started.",
	})
	replicaRequestsLimit = promauto.With(metrics.Registry).NewGauge(prometheus.GaugeOpts{
		Name: metricPrefix + "replica_requests_limit",
		Help: "The most completion requests this replica may hold at once; 0 means no bound is set.",
	})
	// replicaRefusals counts by reason, so a full replica is told from a tenant at its share.
	replicaRefusals = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
		Name: metricPrefix + "replica_refusals_total",
		Help: "Completion requests refused because the replica, or the tenant's share of it, was full.",
	}, []string{"reason"})
)

// replicaBound counts the requests one Server holds.
// Its zero value counts and refuses nothing, so a Server built without limits still reports what it holds.
type replicaBound struct {
	mu      sync.Mutex
	limits  ReplicaLimits
	n, peak int
	// tenants holds only tenants with a request held, so it cannot grow with every tenant ever seen.
	tenants map[string]int
}

// enter takes a slot, or reports that the replica is full.
// The check and the count are one step under the lock, because two requests that both saw the last free slot would both take it.
func (b *replicaBound) enter() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limits.Requests > 0 && b.n >= b.limits.Requests {
		return false
	}
	b.n++
	replicaRequests.Inc()
	if b.n > b.peak {
		b.peak = b.n
		replicaRequestsPeak.Set(float64(b.peak))
	}
	return true
}

func (b *replicaBound) leave() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n--
	replicaRequests.Dec()
}

// enterTenant counts a request against its tenant's share, or reports that the share is full.
// It runs once the key has named a tenant, which is after enter, so the request already holds a slot either way.
func (b *replicaBound) enterTenant(tenant string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limits.TenantRequests == 0 {
		return true
	}
	if b.tenants[tenant] >= b.limits.TenantRequests {
		return false
	}
	if b.tenants == nil {
		b.tenants = map[string]int{}
	}
	b.tenants[tenant]++
	return true
}

func (b *replicaBound) leaveTenant(tenant string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limits.TenantRequests == 0 {
		return
	}
	if b.tenants[tenant] <= 1 {
		delete(b.tenants, tenant)
		return
	}
	b.tenants[tenant]--
}

// held is the count now and the highest it has been.
func (b *replicaBound) held() (n, peak int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.n, b.peak
}

// SetReplicaLimits installs the replica bound.
// It is called before the Server serves, because a share that changed under held requests would release counts it never took.
func (s *Server) SetReplicaLimits(l ReplicaLimits) error {
	if err := l.Validate(); err != nil {
		return err
	}
	s.replica.mu.Lock()
	defer s.replica.mu.Unlock()
	s.replica.limits = l
	replicaRequestsLimit.Set(float64(l.Requests))
	return nil
}

// bounded runs next only while the replica has a slot, and gives the slot back however next ends.
// The release is deferred so that a panic in next, which the HTTP server recovers, cannot keep a slot for ever.
func (s *Server) bounded(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.replica.enter() {
			s.refuseReplica(w, "", codeReplicaFull)
			return
		}
		defer s.replica.leave()
		next(w, r)
	}
}

// refuseReplica answers a request the bound refused.
// 503 and not 429, because the replica being full says nothing about the caller's own rate.
// The retry hint is short and spread, because a slot frees as soon as any held request ends.
func (s *Server) refuseReplica(w http.ResponseWriter, tenant, code string) {
	replicaRefusals.WithLabelValues(code).Inc()
	requests.WithLabelValues(tenant, "", strconv.Itoa(http.StatusServiceUnavailable)).Inc()
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(time.Second)))
	msg := "this gateway replica already holds as many requests as it may"
	if code == codeReplicaTenantFull {
		msg = "the tenant already holds its share of this gateway replica's requests"
	}
	writeJSONErrorCode(w, http.StatusServiceUnavailable, code, msg)
}
