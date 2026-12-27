package gateway

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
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

// allBackends retires the connections to every backend, for a change whose Service nobody can name.
const allBackends = ""

// serviceSuffix ends the host of every backend the router names, and of no Pod's address.
const serviceSuffix = ".svc"

// renewed parts the round of a backend's connections from its host in the name they are pooled under.
// No host name holds one.
const renewed = "~"

// retiringTransport sends the requests to each backend over connections of the current round, and leaves those of earlier rounds behind.
//
// A connection to a Service's address stays with the Pod it was opened to, also after that Pod has left the Service.
// Steady traffic never lets it idle out, so an engine taken out of its Service would go on answering.
// Closing the idle connections is not enough, because one that is busy at that moment would return to the pool.
// So the round is a part of the name the transport pools by: what is running finishes on its connection, and no later request finds it.
// Each backend has its own round, so an engine that keeps leaving costs only its own backend new handshakes.
// All of them share one transport, because its cap on idle connections is what bounds the gateway's file descriptors.
type retiringTransport struct {
	shared *http.Transport
	mu     sync.Mutex
	round  uint64
	rounds map[string]uint64
	due    map[string][]*time.Timer
}

func newRetiringTransport(shared *http.Transport) *retiringTransport {
	dial, proxy := shared.DialContext, shared.Proxy
	shared.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, host, found := strings.Cut(addr, renewed)
		if found {
			addr = host
		}
		return dial(ctx, network, addr)
	}
	// A request is given a round only after the proxy was asked about its real host, so one that has a round needs none.
	shared.Proxy = func(req *http.Request) (*url.URL, error) {
		if proxy == nil || strings.Contains(req.URL.Host, renewed) {
			return nil, nil
		}
		return proxy(req)
	}
	return &retiringTransport{shared: shared, rounds: map[string]uint64{}, due: map[string][]*time.Timer{}}
}

// RoundTrip implements http.RoundTripper.
func (t *retiringTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	name := t.pooledAs(req.URL.Host, req.URL.Hostname())
	if name == req.URL.Host {
		return t.shared.RoundTrip(req)
	}
	// A connection to a proxy is the proxy's to place, and it has to be told the real host.
	if via, err := t.shared.Proxy(req); err != nil || via != nil {
		return t.shared.RoundTrip(req)
	}
	out := req.WithContext(req.Context())
	u := *req.URL
	out.URL, out.Host = &u, cmp.Or(req.Host, req.URL.Host)
	out.URL.Host = name
	resp, err := t.shared.RoundTrip(out)
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}

// pooledAs is the name the connections to host are pooled under now.
// A Pod's own address keeps its name, because a connection to it can reach no other engine.
func (t *retiringTransport) pooledAs(host, name string) string {
	if !strings.HasSuffix(name, serviceSuffix) {
		return host
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	round := max(t.rounds[name], t.rounds[allBackends])
	if round == 0 {
		return host
	}
	return strconv.FormatUint(round, 10) + renewed + host
}

// left retires the backend's connections at each of retireAfter.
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

// retireLocked begins a round.
// The connections of the one before are never used again and close when they have been idle for idleConnTimeout.
func (t *retiringTransport) retireLocked(backend string) {
	t.round++
	if backend == allBackends {
		clear(t.rounds)
	}
	t.rounds[backend] = t.round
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
	t := newRetiringTransport(newTransport(s.responseHeaderTimeout))
	if _, err := informer.AddEventHandler(retireOnLeave(t.left)); err != nil {
		return fmt.Errorf("watch the engines' endpoints: %w", err)
	}
	// Through the same Once as the default, so a first request cannot put that one back.
	s.transportOnce.Do(func() { s.transport, s.retiring = t.shared, t })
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
