package gateway

import (
	"context"
	"fmt"
	"net/http"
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

// retiringTransport sends requests over one pool of connections until it is told to leave that pool behind.
//
// A connection to a Service's address stays with the Pod it was opened to, also after that Pod has left the Service.
// Steady traffic never lets it idle out, so an engine taken out of its Service would go on answering.
// A new pool is started rather than the idle connections closed, because one that is busy at that moment would return to the pool.
// What is running finishes on the pool it began on.
type retiringTransport struct {
	fresh func() *http.Transport
	mu    sync.Mutex
	now   *http.Transport
}

func newRetiringTransport(fresh func() *http.Transport) *retiringTransport {
	return &retiringTransport{fresh: fresh, now: fresh()}
}

// RoundTrip implements http.RoundTripper.
func (t *retiringTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	now := t.now
	t.mu.Unlock()
	return now.RoundTrip(req)
}

func (t *retiringTransport) retire() {
	next := t.fresh()
	t.mu.Lock()
	old := t.now
	t.now = next
	t.mu.Unlock()
	old.CloseIdleConnections()
}

// RetireLeftEndpoints makes the gateway open new connections once an engine has left its Service.
//
// It is called before the server serves, and only when the operator asked for it, because each change costs every backend a handshake.
// It covers engines reached in the clear; the mutual TLS transport keeps its own pool.
func (s *Server) RetireLeftEndpoints(ctx context.Context, ca cache.Cache) error {
	informer, err := ca.GetInformer(ctx, &discoveryv1.EndpointSlice{})
	if err != nil {
		return fmt.Errorf("watch the engines' endpoints: %w", err)
	}
	t := newRetiringTransport(func() *http.Transport { return newTransport(s.responseHeaderTimeout) })
	if _, err := informer.AddEventHandler(retireOnLeave(func() {
		for _, d := range retireAfter {
			time.AfterFunc(d, t.retire)
		}
	})); err != nil {
		return fmt.Errorf("watch the engines' endpoints: %w", err)
	}
	// Through the same Once as the default, so a first request cannot put that one back.
	s.transportOnce.Do(func() { s.transport = t })
	return nil
}

// retireOnLeave calls retire when an address that was ready no longer is.
func retireOnLeave(retire func()) toolscache.ResourceEventHandlerFuncs {
	return toolscache.ResourceEventHandlerFuncs{
		UpdateFunc: func(before, after any) {
			b, okB := before.(*discoveryv1.EndpointSlice)
			a, okA := after.(*discoveryv1.EndpointSlice)
			if okB && okA && someLeft(b, a) {
				retire()
			}
		},
		// What a deleted slice held is not read, because a missed deletion arrives without the object.
		DeleteFunc: func(any) { retire() },
	}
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
