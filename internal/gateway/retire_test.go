package gateway

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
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
	tr.retire()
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
	first := sent.now
	informer, err := informers.FakeInformerFor(t.Context(), &discoveryv1.EndpointSlice{})
	if err != nil {
		t.Fatal(err)
	}
	left := &discoveryv1.EndpointSlice{Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"a"}}}}
	informer.Update(left, &discoveryv1.EndpointSlice{})
	for range 200 {
		sent.mu.Lock()
		moved := sent.now != first
		sent.mu.Unlock()
		if moved {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("an engine left and its connections were kept")
}

func TestOnlyAnEngineThatLeavesRetiresConnections(t *testing.T) {
	yes, no := true, false
	slice := func(ready map[string]*bool) *discoveryv1.EndpointSlice {
		s := &discoveryv1.EndpointSlice{}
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
		retireOnLeave(func() { got++ }).OnUpdate(slice(c.before), slice(c.after))
		if got != c.want {
			t.Errorf("%s: retired %d times, want %d", name, got, c.want)
		}
	}
	got := 0
	retireOnLeave(func() { got++ }).OnDelete(slice(nil))
	if got != 1 {
		t.Errorf("a deleted slice retired %d times, want 1", got)
	}
}
