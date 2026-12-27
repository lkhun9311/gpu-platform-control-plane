package gateway

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
)

// The address stands for a Service: which engine a new connection reaches changes, and an open one keeps its engine.
func TestAnEngineThatLeftItsServiceAnswersOnlyUntilTheConnectionsAreRetired(t *testing.T) {
	engine := func(name string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, name+" as "+r.Host) }))
		t.Cleanup(s.Close)
		return s
	}
	stale, right := engine("stale"), engine("right")
	var behind atomic.Pointer[string]
	point := func(s *httptest.Server) { a := s.Listener.Addr().String(); behind.Store(&a) }
	service, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	go func() {
		for {
			c, err := service.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", *behind.Load())
			if err != nil {
				_ = c.Close()
				continue
			}
			go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
			go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
		}
	}()
	shared := newTransport(0)
	// The proxy of the environment is asked about the real host only.
	shared.Proxy = func(req *http.Request) (*url.URL, error) {
		if req.URL.Host != "m.t.svc:8000" {
			t.Errorf("the proxy was asked about %q", req.URL.Host)
		}
		return nil, nil
	}
	shared.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "m.t.svc:8000" {
			t.Errorf("it dials %q", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, service.Addr().String())
	}
	tr := newRetiringTransport(shared)
	ask := func() string {
		req, err := http.NewRequest(http.MethodGet, "http://m.t.svc:8000", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.Request != req {
			t.Error("the answer names another request")
		}
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	point(stale)
	if got := ask(); got != "stale as m.t.svc:8000" {
		t.Fatalf("the first answer came from %q", got)
	}
	point(right)
	if got := ask(); got != "stale as m.t.svc:8000" {
		t.Fatalf("an open connection moved to %q, so this test shows nothing", got)
	}
	tr.retire(allBackends)
	if got := ask(); got != "right as m.t.svc:8000" {
		t.Fatalf("after the connections were retired %q answered", got)
	}
}

// Without this a server that never installs the transport would still pass the two tests around it.
func TestTheServerSendsOverTheTransportItsEndpointsRetire(t *testing.T) {
	s := &Server{}
	informers := &informertest.FakeInformers{Scheme: clientgoscheme.Scheme}
	if err := s.RetireLeftEndpoints(t.Context(), informers); err != nil {
		t.Fatal(err)
	}
	sent, ok := s.sharedTransport().(engineRoundTripper).plain.(*retiringTransport)
	if !ok {
		t.Fatalf("the server sends over %T", s.sharedTransport().(engineRoundTripper).plain)
	}
	// The way without reuse is derived from the same transport, so it has to be there when this one replaced the default.
	if !s.unpooledTransport().(engineRoundTripper).plain.(*http.Transport).DisableKeepAlives {
		t.Fatal("a backend with several engines would be sent over kept connections")
	}
	first, other := now(sent, "m.t.svc"), now(sent, "other.t.svc")
	informer, err := informers.FakeInformerFor(t.Context(), &discoveryv1.EndpointSlice{})
	if err != nil {
		t.Fatal(err)
	}
	informer.Update(sliceOf("m", "a"), sliceOf("m"))
	for range 200 {
		if now(sent, "m.t.svc") != first {
			if now(sent, "other.t.svc") != other {
				t.Fatal("the connections to another backend were left behind too")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("an engine left and its connections were kept")
}

// now is the name the connections to a backend are pooled under.
func now(t *retiringTransport, host string) string { return t.pooledAs(host+":8000", host) }

// sliceOf is what the Service named service holds in the namespace t.
func sliceOf(service string, addresses ...string) *discoveryv1.EndpointSlice {
	s := &discoveryv1.EndpointSlice{}
	s.Namespace, s.Labels = "t", map[string]string{discoveryv1.LabelServiceName: service}
	for _, a := range addresses {
		s.Endpoints = append(s.Endpoints, discoveryv1.Endpoint{Addresses: []string{a}})
	}
	return s
}

func TestABackendWhoseEngineKeepsLeavingCostsNoOtherBackendItsConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := newRetiringTransport(newTransport(0))
		other := now(tr, "other.t.svc")
		renewed, last := 0, now(tr, "m.t.svc")
		look := func() {
			if name := now(tr, "m.t.svc"); name != last {
				renewed, last = renewed+1, name
			}
		}
		// Five times within ten seconds, so each time the later renewals of the one before are still due.
		for range 5 {
			tr.left("m.t.svc")
			look()
			time.Sleep(time.Second)
			synctest.Wait()
			look()
		}
		if renewed != 5 {
			t.Errorf("five departures renewed the connections %d times before the last one settled, want 5", renewed)
		}
		for range 20 {
			time.Sleep(time.Second)
			synctest.Wait()
			look()
		}
		// Each departure at once, and the two later renewals only after the last.
		if renewed != 7 {
			t.Errorf("five departures renewed the connections %d times, want 7", renewed)
		}
		if now(tr, "other.t.svc") != other {
			t.Error("another backend lost its connections")
		}
	})
}

// A picked engine is dialled by its own address, so its connections cannot reach another one.
func TestAPodsAddressIsNeverRenewedAndEveryServiceIs(t *testing.T) {
	tr := newRetiringTransport(newTransport(0))
	tr.retire("m.t.svc")
	tr.retire(allBackends)
	if got := now(tr, "192.0.2.1"); got != "192.0.2.1:8000" {
		t.Errorf("the address of a Pod is pooled as %q", got)
	}
	if a, b := now(tr, "m.t.svc"), now(tr, "other.t.svc"); a != "2~m.t.svc:8000" || b != "2~other.t.svc:8000" {
		t.Errorf("after all were retired they are pooled as %q and %q", a, b)
	}
}

// Mutation that turns this red: give each backend a transport of its own.
func TestTheCapOnIdleConnectionsHoldsAcrossBackendsAndRounds(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer engine.Close()
	shared := newTransport(0)
	shared.MaxIdleConns = 2
	var open atomic.Int64
	shared.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, engine.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		open.Add(1)
		return &counted{Conn: c, open: &open}, nil
	}
	tr := newRetiringTransport(shared)
	for i := range 9 {
		host := fmt.Sprintf("m%d.t.svc", i%3)
		req, err := http.NewRequest(http.MethodGet, "http://"+host+":8000", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		tr.retire(host)
	}
	for range 200 {
		if open.Load() <= 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("%d connections are open, and the cap is 2", open.Load())
}

type counted struct {
	net.Conn
	open *atomic.Int64
	once sync.Once
}

func (c *counted) Close() error {
	c.once.Do(func() { c.open.Add(-1) })
	return c.Conn.Close()
}

func TestOnlyAnEngineThatLeavesRetiresConnections(t *testing.T) {
	yes, no := true, false
	slice := func(ready map[string]*bool) *discoveryv1.EndpointSlice {
		s := sliceOf("m")
		for a, r := range ready {
			s.Endpoints = append(s.Endpoints, discoveryv1.Endpoint{Addresses: []string{a}, Conditions: discoveryv1.EndpointConditions{Ready: r}})
		}
		return s
	}
	for name, c := range map[string]struct {
		before, after map[string]*bool
		want          int
	}{
		"one was removed":             {map[string]*bool{"a": &yes, "b": &yes}, map[string]*bool{"a": &yes}, 1},
		"one is no longer ready":      {map[string]*bool{"a": &yes, "b": nil}, map[string]*bool{"a": &yes, "b": &no}, 1},
		"one was added":               {map[string]*bool{"a": &yes}, map[string]*bool{"a": &yes, "b": &yes}, 0},
		"one that was not ready left": {map[string]*bool{"a": &yes, "b": &no}, map[string]*bool{"a": &yes}, 0},
		"nothing changed":             {map[string]*bool{"a": &yes}, map[string]*bool{"a": &yes}, 0},
	} {
		got := 0
		retireOnLeave(func(backend string) {
			if backend != "m.t.svc" {
				t.Errorf("%s: it retires %q", name, backend)
			}
			got++
		}).OnUpdate(slice(c.before), slice(c.after))
		if got != c.want {
			t.Errorf("%s: retired %d times, want %d", name, got, c.want)
		}
	}
	// A deletion that was missed arrives in a wrapper, and one whose Service nobody can name retires every backend.
	for name, c := range map[string]struct {
		gone any
		want string
	}{
		"a deleted slice":            {sliceOf("m", "a"), "m.t.svc"},
		"a deletion that was missed": {toolscache.DeletedFinalStateUnknown{Key: "t/x", Obj: sliceOf("m", "a")}, "m.t.svc"},
		"one without its object":     {toolscache.DeletedFinalStateUnknown{Key: "t/x"}, allBackends},
		"one without a Service":      {&discoveryv1.EndpointSlice{}, allBackends},
	} {
		got := []string{}
		retireOnLeave(func(backend string) { got = append(got, backend) }).OnDelete(c.gone)
		if len(got) != 1 || got[0] != c.want {
			t.Errorf("%s retired %q, want %q", name, got, c.want)
		}
	}
}
