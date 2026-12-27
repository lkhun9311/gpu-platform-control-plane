package gateway

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, name) }))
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
	tr := newRetiringTransport(func() *http.Transport { return newTransport(0) })
	ask := func() string {
		req, err := http.NewRequest(http.MethodGet, "http://"+service.Addr().String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	point(stale)
	if got := ask(); got != "stale" {
		t.Fatalf("the first answer came from %q", got)
	}
	point(right)
	if got := ask(); got != "stale" {
		t.Fatalf("an open connection moved to %q, so this test shows nothing", got)
	}
	tr.retire(allBackends)
	if got := ask(); got != "right" {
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
		t.Fatalf("the server sends over %T", s.transport)
	}
	first, other := sent.pool("m.t.svc"), sent.pool("other.t.svc")
	informer, err := informers.FakeInformerFor(t.Context(), &discoveryv1.EndpointSlice{})
	if err != nil {
		t.Fatal(err)
	}
	informer.Update(sliceOf("m", "a"), sliceOf("m"))
	for range 200 {
		if sent.pool("m.t.svc") != first {
			if sent.pool("other.t.svc") != other {
				t.Fatal("the connections to another backend were left behind too")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("an engine left and its connections were kept")
}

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
		made := 0
		tr := newRetiringTransport(func() *http.Transport { made++; return newTransport(0) })
		other := tr.pool("other.t.svc")
		renewed, last := 0, tr.pool("m.t.svc")
		look := func() {
			if now := tr.pool("m.t.svc"); now != last {
				renewed, last = renewed+1, now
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
			t.Errorf("five departures renewed the pool %d times before the last one settled, want 5", renewed)
		}
		for range 20 {
			time.Sleep(time.Second)
			synctest.Wait()
			look()
		}
		// Each departure at once, and the two later renewals only after the last.
		if renewed != 7 {
			t.Errorf("five departures renewed the pool %d times, want 7", renewed)
		}
		if tr.pool("other.t.svc") != other || made != 1+1+7 {
			t.Errorf("another backend lost its pool, or %d pools were made where 9 were due", made)
		}
	})
}

// A picked engine is dialled by its own address, so its connections cannot reach another one and one pool holds them all.
func TestAddressesOfPodsShareOnePool(t *testing.T) {
	tr := newRetiringTransport(func() *http.Transport { return newTransport(0) })
	if tr.pool("192.0.2.1") != tr.pool("192.0.2.2") || tr.pool("192.0.2.1") == tr.pool("m.t.svc") {
		t.Error("a pool is kept for each Pod, or a Service shares the Pods'")
	}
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
