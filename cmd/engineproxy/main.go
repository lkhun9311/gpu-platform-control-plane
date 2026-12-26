// Command engineproxy stands in front of an engine and lets only the gateway in, over mutual TLS.
//
// The operator renders it beside the engine of an InferenceDeployment with spec.engineTransport MTLS.
// docs/superpowers/specs/2026-12-26-gateway-engine-mtls-design.md describes it.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
)

// drainGrace is how long running responses get after the stop signal.
// The kubelet stops this container only after the engine's has ended, so what is left by then is the last bytes on their way.
const drainGrace = 5 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "engine-proxy:", err)
		os.Exit(1)
	}
}

func run() error {
	var port int
	var dir string
	flag.IntVar(&port, "port", 8080, "the serving port: held on the Pod's address here, and on the loopback address by the engine")
	flag.StringVar(&dir, "tls-dir", "", "the directory with tls.crt, tls.key and ca.crt")
	flag.Parse()
	// The Pod's own address and not every address, because the engine listens on the same port of the loopback one.
	ip := os.Getenv("POD_IP")
	if net.ParseIP(ip) == nil {
		return fmt.Errorf("POD_IP %q is not an address", ip)
	}
	loader, err := enginetls.Open(dir)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	at := func(ip string, port int) string { return net.JoinHostPort(ip, strconv.Itoa(port)) }
	engine := &url.URL{Scheme: "http", Host: at("127.0.0.1", port)}
	return enginetls.NewProxy(loader, engine).Run(ctx, at(ip, port), at(ip, enginetls.OpsPort), drainGrace)
}
