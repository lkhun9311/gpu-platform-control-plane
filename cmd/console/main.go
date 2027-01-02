/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command console serves the operations console (web/console) behind Google sign-in.
//
// docs/superpowers/specs/2026-12-26-console-oidc-sign-in-design.md has the decisions and the steps that create the OAuth client.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/console"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		slog.Error("the console stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	addr, handler, err := setup(args)
	if err != nil {
		return err
	}
	server := newServer(addr, handler)
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	slog.Info("serving the console", "address", addr)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	grace, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return server.Shutdown(grace)
}

// newServer bounds how long a client may hold a connection without using it; both are settings, not measurements.
func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
}

// setup turns the flags into a handler, or says which setting is missing.
func setup(args []string) (string, http.Handler, error) {
	fs := flag.NewFlagSet("console", flag.ContinueOnError)
	addr := fs.String("listen-address", "127.0.0.1:8090", "Address to serve on; TLS is ended in front of it.")
	files := fs.String("files", "web/console/dist", "Directory of the built page (npm run build).")
	signIn := fs.String("sign-in", "disabled",
		"google signs people in; disabled serves the page and refuses every request for data.")
	publicURL := fs.String("public-url", "", "Origin people open the console at; Google sends them back to its /auth/callback.")
	clientID := fs.String("google-client-id", "", "OAuth client ID; the control API must expect it as the audience.")
	secretFile := fs.String("google-client-secret-file", "", "File holding the OAuth client secret.")
	apiURL := fs.String("control-api-url", "", "The control API's REST port.")
	apiCA := fs.String("control-api-ca-file", "", "CA that signed the control API's certificate; empty trusts the system's.")
	apiPlaintext := fs.Bool("control-api-plaintext", false,
		"Send people's tokens to the control API over http on a network you trust.")
	k8sURL := fs.String("kubernetes-url", "", "A read-only path to the apiserver, such as kubectl proxy; for administrators only.")
	promURL := fs.String("prometheus-url", "", "Prometheus; for administrators, and for the request rate on a tenant's own usage panel.")
	gatewayURL := fs.String("gateway-url", "", "The gateway's user port, for the chat playground; empty leaves the playground out.")
	gatewayKeys := fs.String("gateway-keys-dir", "",
		"Directory with one file per tenant, named after the tenant and holding one of its API keys, such as a mounted Secret.")
	gatewayPlaintext := fs.Bool("gateway-plaintext", false, "Send tenants' keys to the gateway over http on a network you trust.")
	var evidence incident.Sources
	fs.StringVar(&evidence.Logs.URL, "logs-url", "", "The log store of config/incident-logs; for administrators only.")
	logsCred := fs.String("logs-credentials-file", "", "File with the log store's reader token.")
	fs.StringVar(&evidence.Traces.URL, "traces-url", "", "The trace store, Jaeger's query address; for administrators only.")
	fs.StringVar(&evidence.Billing.URL, "billing-url", "", "The billing service; a tenant's people get their own tenant's invoices through it.")
	billingCred := fs.String("billing-credentials-file", "", "File with billing's user:password or a bearer token.")
	fs.StringVar(&evidence.GatewayNamespace, "gateway-namespace", "gpu-platform-control-plane-system",
		"Where the gateway runs; request lines from any other namespace are not evidence.")
	evidencePlaintext := fs.Bool("evidence-plaintext", false,
		"Send the log store's and billing's credentials over http on a network you trust.")
	if err := fs.Parse(args); err != nil {
		return "", nil, err
	}
	cfg := console.Config{
		Provider: console.Google, ClientID: *clientID, PublicURL: *publicURL,
		ControlAPIURL: *apiURL, ControlAPIPlaintext: *apiPlaintext, KubernetesURL: *k8sURL, PrometheusURL: *promURL,
		GatewayURL: *gatewayURL, GatewayKeysDir: *gatewayKeys, GatewayPlaintext: *gatewayPlaintext,
		EvidencePlaintext: *evidencePlaintext,
		Files:             http.Dir(*files),
	}
	var err error
	if evidence.Logs.Authorization, err = incident.ReadAuthorization(*logsCred); err != nil {
		return "", nil, fmt.Errorf("--logs-credentials-file: %w", err)
	}
	if evidence.Billing.Authorization, err = incident.ReadAuthorization(*billingCred); err != nil {
		return "", nil, fmt.Errorf("--billing-credentials-file: %w", err)
	}
	cfg.Evidence = evidence
	switch *signIn {
	case "google":
		cfg.SignIn = true
	case "disabled":
		slog.Warn("sign-in is disabled, so the console serves no data; see --sign-in")
	default:
		return "", nil, fmt.Errorf("--sign-in is %q; it is google or disabled", *signIn)
	}
	if _, err := os.Stat(filepath.Join(*files, "index.html")); err != nil {
		return "", nil, fmt.Errorf("--files holds no built page: %w", err)
	}
	if cfg.SignIn {
		if *secretFile == "" {
			return "", nil, errors.New("--sign-in=google needs --google-client-secret-file")
		}
		secret, err := console.ReadSecret(*secretFile)
		if err != nil {
			return "", nil, fmt.Errorf("--google-client-secret-file: %w", err)
		}
		cfg.ClientSecret = secret
	}
	if *apiCA != "" {
		pem, err := os.ReadFile(*apiCA)
		if err != nil {
			return "", nil, fmt.Errorf("--control-api-ca-file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return "", nil, errors.New("--control-api-ca-file holds no certificate")
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		cfg.ControlAPIClient = &http.Client{Transport: transport}
	}
	server, err := console.NewServer(cfg)
	if err != nil {
		return "", nil, err
	}
	return *addr, server.Handler(), nil
}
