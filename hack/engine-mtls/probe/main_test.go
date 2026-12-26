package main

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls/enginetlstest"
)

// The words hack/engine-mtls-kind.sh looks for must come from the engine's refusal alone.
// The engine is reached by its address here, as the script reaches a Pod.
// Mutations that turn this red: verify the address instead of the name, and verify nothing.
func TestARefusalNamesTheSideThatRefused(t *testing.T) {
	ca := enginetlstest.NewCA(t)
	engine := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the engine was reached")
	}))
	defer engine.Close()
	at, err := url.Parse(engine.URL)
	if err != nil {
		t.Fatal(err)
	}
	l, err := enginetls.Open(ca.Dir(enginetlstest.Engine("chat", "a")))
	if err != nil {
		t.Fatal(err)
	}
	p := enginetls.NewProxy(l, at)
	p.ErrorLog = log.New(io.Discard, "", 0)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = p.Serve(ctx, ln, time.Second) }()
	defer func() { cancel(); <-done }()

	other := ca.Dir(enginetlstest.Engine("chat", "b"))
	for _, c := range []struct{ name, ca, cert, want string }{
		{"chat.a.svc", other, "", "certificate required"},
		{"chat.a.svc", other, other, "bad certificate"},
		{"chat.b.svc", other, other, "failed to verify certificate"},
		{"chat.a.svc", enginetlstest.NewCA(t).Dir(enginetlstest.Gateway()), "", "failed to verify certificate"},
	} {
		to := "https://" + ln.Addr().String() + "/v1/chat/completions"
		cfg, err := engineTLS(to, filepath.Join(c.ca, "..data", "ca.crt"), c.name, dataOf(c.cert))
		if err != nil {
			t.Fatal(err)
		}
		out := ask(to, "probe", false, cfg)
		if out.Status != 0 || !strings.Contains(out.Error, c.want) {
			t.Errorf("%+v: %+v", c, out)
		}
		if c.want != "failed to verify certificate" && !slices.Equal(out.Names, []string{"chat.a.svc"}) {
			t.Errorf("%+v: the engine's certificate is not reported: %+v", c, out)
		}
	}

	if _, err := engineTLS("https://chat.a.svc", "", "chat.a.svc", ""); err == nil {
		t.Error("an https URL without a CA was accepted")
	}
	if _, err := engineTLS("https://chat.a.svc", filepath.Join(other, "..data", "ca.crt"), "", ""); err == nil {
		t.Error("an https URL without a name was accepted")
	}
}

// dataOf is where enginetlstest keeps the files of dir, or empty for no directory.
func dataOf(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "..data")
}
