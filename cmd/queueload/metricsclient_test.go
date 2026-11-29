package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// resolving makes "localhost" resolve to the given addresses for one test.
func resolving(t *testing.T, addrs ...string) {
	t.Helper()
	prev := lookupIP
	t.Cleanup(func() { lookupIP = prev })
	lookupIP = func(string) ([]net.IP, error) {
		ips := make([]net.IP, 0, len(addrs))
		for _, a := range addrs {
			ips = append(ips, net.ParseIP(a))
		}
		return ips, nil
	}
}

// TestANonLoopbackMetricsURLIsRefusedBeforeAnyRequest is the guard the skipped certificate check depends on.
//
// Certificate checks are off for the metrics endpoint.
// With any URL accepted, a typo could send the request and the bearer token to a remote host over unverified TLS.
// No client is returned for these, so main exits before the first request.
func TestANonLoopbackMetricsURLIsRefusedBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		url      string
		resolves []string
	}{
		{url: "https://example.com/metrics"},
		{url: "https://10.0.0.1/metrics"},
		{url: "https://10.0.0.1:8443/metrics"},
		{url: "https://[2001:db8::1]:8443/metrics"},
		{url: "https://localhost:18443/metrics", resolves: []string{"10.0.0.1"}},
		{url: "https://localhost:18443/metrics", resolves: []string{"127.0.0.1", "10.0.0.1"}},
		{url: "https://localhost:18443/metrics", resolves: nil},
		{url: "https:///metrics"},
		{url: "localhost:18443/metrics"},
	} {
		resolving(t, tc.resolves...)
		c, err := metricsClientFor(tc.url)
		if err == nil || c != nil {
			t.Errorf("metricsClientFor(%q) with localhost=%v = (%v, %v), want a refusal and no client",
				tc.url, tc.resolves, c, err)
		}
	}
}

func TestALoopbackMetricsURLIsAccepted(t *testing.T) {
	for _, tc := range []struct {
		url      string
		resolves []string
	}{
		{url: "https://127.0.0.1:18443/metrics"},
		{url: "https://127.0.0.2:18443/metrics"},
		{url: "https://[::1]:18443/metrics"},
		{url: "https://localhost:18443/metrics", resolves: []string{"127.0.0.1", "::1"}},
		{url: "https://LOCALHOST:18443/metrics", resolves: []string{"127.0.0.1"}},
	} {
		resolving(t, tc.resolves...)
		c, err := metricsClientFor(tc.url)
		if err != nil || c == nil {
			t.Errorf("metricsClientFor(%q) = (%v, %v), want a client", tc.url, c, err)
		}
	}
}

// TestTheAcceptedClientReadsASelfSignedLoopbackEndpoint keeps the port-forward working.
//
// The operator serves metrics with a self-signed certificate, so the guard must not turn certificate checks back on.
func TestTheAcceptedClientReadsASelfSignedLoopbackEndpoint(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(allThree))
	}))
	t.Cleanup(srv.Close)

	c, err := metricsClientFor(srv.URL)
	if err != nil {
		t.Fatalf("metricsClientFor(%q): %v", srv.URL, err)
	}
	prev := metricsClient
	t.Cleanup(func() { metricsClient = prev })
	metricsClient = c
	if _, err := readMetrics(srv.URL); err != nil {
		t.Fatalf("readMetrics over a self-signed loopback endpoint: %v", err)
	}
}

// TestARedirectAwayFromLoopbackIsNotFollowed closes the path a startup check alone would leave open.
func TestARedirectAwayFromLoopbackIsNotFollowed(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/metrics", http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	c, err := metricsClientFor(srv.URL)
	if err != nil {
		t.Fatalf("metricsClientFor(%q): %v", srv.URL, err)
	}
	resp, err := c.Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("a redirect to example.com was followed with status %d", resp.StatusCode)
	}
	if !strings.Contains(err.Error(), "redirect") {
		t.Errorf("error = %v, want one that names the redirect", err)
	}
}

// TestADialedPeerOffLoopbackIsRefused covers a name that resolves differently at dial time than at startup.
func TestADialedPeerOffLoopbackIsRefused(t *testing.T) {
	if err := requireLoopbackPeer(&net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 18443}); err == nil {
		t.Error("a peer at 10.0.0.1 was accepted")
	}
	if err := requireLoopbackPeer(&net.TCPAddr{IP: net.ParseIP("::1"), Port: 18443}); err != nil {
		t.Errorf("a peer at ::1 was refused: %v", err)
	}
}
