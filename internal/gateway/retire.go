package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
)

// retireAfter is when the pooled connections are left behind once an engine has left its Service.
//
// Once is not enough: kube-proxy learns of the change by a watch of its own and writes its rules up to about a second later,
// so a connection dialled in between can reach the engine that left and would then be reused for as long as traffic lasts.
// The later two are margins and not measurements.
var retireAfter = []time.Duration{0, 2 * time.Second, 10 * time.Second}

// allBackends retires every pool, for a change whose Service nobody can name.
const allBackends = ""

// serviceSuffix ends the host of every backend the router names, and of no Pod's address.
const serviceSuffix = ".svc"

// retiringTransport sends the requests to each backend over a pool of connections of its own until it is told to leave that pool behind.
//
// A connection to a Service's address stays with the Pod it was opened to, also after that Pod has left the Service.
// Steady traffic never lets it idle out, so an engine taken out of its Service would go on answering.
// A new pool is started rather than the idle connections closed, because one that is busy at that moment would return to the pool.
// What is running finishes on the pool it began on.
// Each backend has its own pool, so an engine that keeps leaving costs only its own backend new handshakes.
type retiringTransport struct {
	fresh func() *http.Transport
	mu    sync.Mutex
	pools map[string]*http.Transport
	due   map[string][]*time.Timer
}

func newRetiringTransport(fresh func() *http.Transport) *retiringTransport {
	return &retiringTransport{fresh: fresh, pools: map[string]*http.Transport{}, due: map[string][]*time.Timer{}}
}

// RoundTrip implements http.RoundTripper.
func (t *retiringTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.pool(req.URL.Hostname()).RoundTrip(req)
}

// pool is the one that requests to host go over now.
// Addresses of Pods share one, because there is no end to them and a connection to one can reach no other engine.
func (t *retiringTransport) pool(host string) *http.Transport {
	if !strings.HasSuffix(host, serviceSuffix) {
		host = allBackends
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.pools[host]
	if p == nil {
		p = t.fresh()
		t.pools[host] = p
	}
	return p
}

// left retires the backend's pool at each of retireAfter.
// What an earlier departure still had due is dropped, because the later one's own renewals come after it and cover both.
func (t *retiringTransport) left(backend string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, timer := range t.due[backend] {
		timer.Stop()
	}
	delete(t.due, backend)
	for _, d := range retireAfter {
		if d == 0 {
			t.retireLocked(backend)
			continue
		}
		t.due[backend] = append(t.due[backend], time.AfterFunc(d, func() { t.retire(backend) }))
	}
}

func (t *retiringTransport) retire(backend string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.retireLocked(backend)
}

// retireLocked forgets the pool, and the next request makes another, so a backend that is gone leaves nothing behind.
func (t *retiringTransport) retireLocked(backend string) {
	for host, p := range t.pools {
		if backend == allBackends || host == backend {
			delete(t.pools, host)
			p.CloseIdleConnections()
		}
	}
}

// RetireLeftEndpoints makes the gateway open new connections to a backend once an engine has left its Service.
//
// It is called before the server serves, and only when the operator asked for it, because each departure costs the backend new handshakes.
// It covers engines reached in the clear; the mutual TLS transport keeps its own pool.
func (s *Server) RetireLeftEndpoints(ctx context.Context, ca cache.Cache) error {
	informer, err := ca.GetInformer(ctx, &discoveryv1.EndpointSlice{})
	if err != nil {
		return fmt.Errorf("watch the engines' endpoints: %w", err)
	}
	t := newRetiringTransport(func() *http.Transport { return newTransport(s.responseHeaderTimeout) })
	if _, err := informer.AddEventHandler(retireOnLeave(t.left)); err != nil {
		return fmt.Errorf("watch the engines' endpoints: %w", err)
	}
	// Through the same Once as the default, so a first request cannot put that one back.
	s.transportOnce.Do(func() { s.transport = t })
	return nil
}

// retireOnLeave calls retire with the backend's host when an address that was ready no longer is.
func retireOnLeave(retire func(backend string)) toolscache.ResourceEventHandlerFuncs {
	return toolscache.ResourceEventHandlerFuncs{
		UpdateFunc: func(before, after any) {
			b, okB := before.(*discoveryv1.EndpointSlice)
			a, okA := after.(*discoveryv1.EndpointSlice)
			if okB && okA && someLeft(b, a) {
				retire(backendOf(b))
			}
		},
		// What a deleted slice held is not compared, because every address in it has left.
		DeleteFunc: func(gone any) {
			if missed, ok := gone.(toolscache.DeletedFinalStateUnknown); ok {
				gone = missed.Obj
			}
			s, _ := gone.(*discoveryv1.EndpointSlice)
			retire(backendOf(s))
		},
	}
}

// backendOf is the host the router gives the Service this slice belongs to, or allBackends when the slice does not say.
func backendOf(s *discoveryv1.EndpointSlice) string {
	if s == nil || s.Labels[discoveryv1.LabelServiceName] == "" {
		return allBackends
	}
	return s.Labels[discoveryv1.LabelServiceName] + "." + s.Namespace + serviceSuffix
}

func someLeft(before, after *discoveryv1.EndpointSlice) bool {
	stays := readyAddresses(after)
	for a := range readyAddresses(before) {
		if !stays[a] {
			return true
		}
	}
	return false
}

func readyAddresses(s *discoveryv1.EndpointSlice) map[string]bool {
	out := map[string]bool{}
	for _, e := range s.Endpoints {
		// The API says that an unset condition is to be read as ready.
		if e.Conditions.Ready == nil || *e.Conditions.Ready {
			for _, a := range e.Addresses {
				out[a] = true
			}
		}
	}
	return out
}
