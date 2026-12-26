// Command probe asks an engine for one completion from inside the cluster, as whoever its flags make it.
// It prints what happened as one line of JSON.
//
// hack/engine-mtls-kind.sh runs it as a caller without a certificate, with another engine's, and in plain HTTP.
// It verifies nothing itself, so whatever refuses it is the engine's side.
package main

import (
	"crypto/tls"
	"encoding/json"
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
	var url, dir, id string
	var get bool
	flag.StringVar(&url, "url", "", "where to send it")
	flag.StringVar(&dir, "cert", "", "directory with tls.crt and tls.key to present; empty presents none")
	flag.StringVar(&id, "id", "probe", "the X-Request-Id, which the engine logs")
	flag.BoolVar(&get, "get", false, "send a GET without a body")
	flag.Parse()
	out := ask(url, dir, id, get)
	line, _ := json.Marshal(out)
	fmt.Println(string(line))
}

func ask(url, dir, id string, get bool) (out outcome) {
	cfg := &tls.Config{InsecureSkipVerify: true} //nolint:gosec // see the command's comment
	if dir != "" {
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "probe:", err)
			os.Exit(1)
		}
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
	}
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
