package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A connection that ends somewhere else is refused even though it answered, so X-Endpoint-Served is a check and not an assumption.
//
// Mutation that turns this red: drop the comparison in pickedTransport.
func TestPickedTransportRefusesAnAnswerFromAnotherAddress(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Header.Get(HeaderDestinationEndpoint))
	}))
	defer elsewhere.Close()
	there := netip.MustParseAddrPort(strings.TrimPrefix(elsewhere.URL, "http://"))
	picked := netip.MustParseAddrPort("192.0.2.7:8090")
	// Something between the gateway and the network sends every connection to the one server.
	diverted := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, there.String())
	}}
	defer diverted.CloseIdleConnections()
	for want, ok := range map[netip.AddrPort]bool{picked: false, there: true} {
		served := false
		req, _ := http.NewRequest(http.MethodPost, "http://"+want.String()+"/", nil)
		resp, err := pickedTransport{base: diverted, want: want, onServed: func() { served = true }}.RoundTrip(req)
		if (err == nil) != ok || served != ok {
			t.Errorf("picked %s, answered by %s: err=%v served=%v", want, there, err, served)
		}
		if err != nil {
			continue
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(got) != want.String() {
			t.Errorf("the engine was told %q was picked, not %s", got, want)
		}
		if req.Header.Get(HeaderDestinationEndpoint) != "" {
			t.Error("the caller's request was changed")
		}
	}
}

// A proxy named in the environment would decide where a picked request goes.
func TestPickedAddressesAreDialledWithoutAProxy(t *testing.T) {
	s := &Server{}
	if s.engineTransport().(*http.Transport).Proxy != nil {
		t.Fatal("the transport to picked addresses honours a proxy setting")
	}
}

// Given a CA, the gateway speaks to a picker only when its certificate names that picker, so per-picker certificates need no change here.
//
// Mutation that turns this red: leave InsecureSkipVerify on when a CA was given.
func TestPickerCertificatesAreCheckedOnceACAIsGiven(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	leaf := func(name string) tls.Certificate {
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{name}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	}
	const picker = "chat-epp.tenant-a.svc"
	handshake := func(c *endpointPickers, cert tls.Certificate) error {
		client, server := net.Pipe()
		defer func() { _, _ = client.Close(), server.Close() }()
		go func() { _ = tls.Server(server, &tls.Config{Certificates: []tls.Certificate{cert}}).Handshake() }()
		return tls.Client(client, c.tlsFor(picker)).Handshake()
	}
	s := &Server{}
	if err := handshake(&s.pickers, leaf("anyone")); err != nil {
		t.Errorf("without a CA a self-signing picker must be accepted: %v", err)
	}
	if err := s.VerifyEndpointPickers(file); err != nil {
		t.Fatal(err)
	}
	if err := handshake(&s.pickers, leaf(picker)); err != nil {
		t.Errorf("the picker's own certificate was refused: %v", err)
	}
	if err := handshake(&s.pickers, leaf("chat-epp.tenant-b.svc")); err == nil {
		t.Error("another tenant's picker was accepted")
	}
	empty := filepath.Join(t.TempDir(), "empty.pem")
	if err := os.WriteFile(empty, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyEndpointPickers(empty); err == nil {
		t.Error("a CA file without a certificate was accepted, and would refuse every picker")
	}
}

// Admission asks every candidate and the attempt loop walks them, so a candidate no request may reach has to be gone before either looks.
//
// Mutation that turns this red: return every candidate behind a delegated head.
func TestPickedDeploymentsStandAlone(t *testing.T) {
	ref := func(name string, d delegation) *BackendRef { return &BackendRef{Name: name, Delegation: d} }
	for want, targets := range map[string][]*BackendRef{
		"d":   {ref("d", delegationInForce), ref("plain", delegationNone), ref("e", delegationInForce)},
		"p q": {ref("p", delegationNone), ref("d", delegationInForce), ref("q", delegationPending)},
		"w":   {ref("w", delegationPending)},
		"":    nil,
	} {
		var got []string
		for _, b := range delegatedTargets(targets) {
			got = append(got, b.Name)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("kept %v, want %q", got, want)
		}
	}
}

// The picker is asked at its Pod's address, which no NO_PROXY entry for cluster names covers.
//
// net/http reads the proxy settings once per process, so the question is asked in a process that starts with one.
// Mutation that turns this red: drop grpc.WithNoProxy.
func TestPickedPickersAreReachedWithoutAProxy(t *testing.T) {
	const child = "GATEWAY_TEST_ASK_THROUGH_PROXY"
	if os.Getenv(child) != "" {
		budget, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		var c endpointPickers
		_, _ = c.ask(t.Context(), budget, netip.MustParseAddrPort("192.0.2.1:9002"), "chat-epp.a.svc", "chat-epp", httptest.NewRequest(http.MethodPost, "/", nil), nil, func() error { return nil })
		return
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	asked := make(chan struct{}, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			_ = c.Close()
			asked <- struct{}{}
		}
	}()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$") //nolint:gosec // this test's own binary
	cmd.Env = append(os.Environ(), child+"=1", "HTTPS_PROXY=http://"+l.Addr().String(), "NO_PROXY=.svc,.cluster.local")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	select {
	case <-asked:
		t.Fatal("the prompt's way to the picker leads through the environment's proxy")
	default:
	}
}
