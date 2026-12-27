// Command probe asks an engine for one completion from inside the cluster, as whoever its flags make it.
// It prints what happened as one line of JSON.
//
// hack/engine-mtls-kind.sh runs it as a caller without a certificate, with another engine's, and in plain HTTP.
// It verifies the engine as the gateway does.
// So a refusal by this side reads as a failed verification and is not taken for the engine's.
package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const completion = `{"model":"chat","stream":true,"max_tokens":2,"messages":[{"role":"user","content":"probe"}]}`

type outcome struct {
	Status int    `json:"status"`
	Body   string `json:"body,omitempty"`
	Error  string `json:"error,omitempty"`
	// Serial and Names are the certificate the engine showed.
	Serial string   `json:"serial,omitempty"`
	Names  []string `json:"names,omitempty"`
}

func main() {
	var url, ca, name, dir, id string
	var get bool
	flag.StringVar(&url, "url", "", "where to send it")
	flag.StringVar(&ca, "ca", "", "file with the CA that must have issued the engine's certificate; an https URL needs it")
	flag.StringVar(&name, "server-name", "",
		"the name that certificate must carry, which a Pod's address does not say; an https URL needs it")
	flag.StringVar(&dir, "cert", "", "directory with tls.crt and tls.key to present; empty presents none")
	flag.StringVar(&id, "id", "probe", "the X-Request-Id, which the engine logs")
	flag.BoolVar(&get, "get", false, "send a GET without a body")
	flag.Parse()
	cfg, err := engineTLS(url, ca, name, dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		os.Exit(1)
	}
	out := ask(url, id, get, cfg)
	line, _ := json.Marshal(out)
	fmt.Println(string(line))
}

// engineTLS is the client side of the handshake, or nil for a URL that has none.
// Without a CA or a name it refuses to start.
// Go would then verify against the image's roots or the address, which no engine here can pass.
func engineTLS(url, ca, name, dir string) (*tls.Config, error) {
	if !strings.HasPrefix(url, "https:") {
		return nil, nil
	}
	if ca == "" || name == "" {
		return nil, errors.New("an https URL needs --ca and --server-name")
	}
	pem, err := os.ReadFile(ca)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: name, RootCAs: x509.NewCertPool()}
	if !cfg.RootCAs.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificate in %s", ca)
	}
	if dir != "" {
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
		if err != nil {
			return nil, err
		}
		// Presented whatever CA the engine names, so that the engine is what refuses it.
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
	}
	return cfg, nil
}

func ask(url, id string, get bool, cfg *tls.Config) (out outcome) {
	method, body := http.MethodPost, io.Reader(strings.NewReader(completion))
	if get {
		method, body = http.MethodGet, nil
	}
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return outcome{Error: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", id)
	// The engine's certificate is known even when it goes on to refuse this side.
	trace := &httptrace.ClientTrace{TLSHandshakeDone: func(s tls.ConnectionState, _ error) {
		if len(s.PeerCertificates) > 0 {
			out.Serial, out.Names = fmt.Sprintf("%x", s.PeerCertificates[0].SerialNumber), s.PeerCertificates[0].DNSNames
		}
	}}
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
	resp, err := c.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if err != nil {
		out.Error = err.Error()
		return out
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	out.Status, out.Body = resp.StatusCode, string(b)
	return out
}
