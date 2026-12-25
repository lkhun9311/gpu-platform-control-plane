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

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

// keepAliveConn is one client connection driven by hand, so a test controls exactly when a request is written on a
// connection the server already answered once.
// net/http's client would hide that moment inside its pool, which is where the failure it pins lives.
type keepAliveConn struct {
	c  net.Conn
	rd *bufio.Reader
}

func dialKeepAlive(t *testing.T, base string) *keepAliveConn {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &keepAliveConn{c: c, rd: bufio.NewReader(c)}
}

// post writes one POST and reads its answer.
// The error is what a client sees when the server closed the connection under the request.
func (k *keepAliveConn) post() (*http.Response, string, error) {
	_ = k.c.SetDeadline(time.Now().Add(5 * time.Second))
	const body = `{"model":"m"}`
	if _, err := io.WriteString(k.c, "POST /v1/chat/completions HTTP/1.1\r\nHost: gw\r\nContent-Type: application/json\r\n"+
		"Content-Length: 13\r\n\r\n"+body); err != nil {
		return nil, "", err
	}
	resp, err := http.ReadResponse(k.rd, nil)
	if err != nil {
		return nil, "", err
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(b), err
}

// closedByPeer reports whether the server has closed the connection, reading with a short deadline.
func (k *keepAliveConn) closedByPeer() bool {
	_ = k.c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err := k.rd.ReadByte()
	var ne net.Error
	return err != nil && (!errors.As(err, &ne) || !ne.Timeout())
}

func answer(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "whole") }

// TestDrainWithoutLingerFailsARequestOnAReusedConnection pins the failure the linger exists for.
// With no linger the drain closes an idle keep-alive connection at the signal, and a request the client writes on it
// afterwards gets no answer at all.
// This is the shape of gwha-run-2's one failed rolling-restart request: conn_reused true, EOF 0.14 ms after the send.
func TestDrainWithoutLingerFailsARequestOnAReusedConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, done, _ := startServeLinger(t, ctx, http.HandlerFunc(answer), 2*time.Second, 0)
	k := dialKeepAlive(t, addr)
	if resp, _, err := k.post(); err != nil || resp.Close {
		t.Fatalf("the first request: err %v, close %v; want a keep-alive answer", err, resp != nil && resp.Close)
	}
	cancel()
	<-done
	resp, _, err := k.post()
	if err == nil {
		t.Fatalf("a request on the idle connection after the drain was answered %d; the drain did not close it", resp.StatusCode)
	}
}

// TestLingerAnswersAReusedConnectionAndAsksTheClientToClose pins the fix.
// During the linger a request on a connection the client already used is answered whole, with Connection: close, and
// the server closes that connection after the answer, so the client's next request opens a new one rather than
// racing the drain.
// Once the last connection is gone the linger ends early, so serve returns long before linger plus grace.
func TestLingerAnswersAReusedConnectionAndAsksTheClientToClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, done, stops := startServeLinger(t, ctx, http.HandlerFunc(answer), 2*time.Second, 10*time.Second)
	k := dialKeepAlive(t, addr)
	if resp, _, err := k.post(); err != nil || resp.Close {
		t.Fatalf("the request before the signal: err %v; want a keep-alive answer", err)
	}
	start := time.Now()
	cancel()
	// Long enough for a drain that started at the signal to have closed the idle connection, as it did without a linger.
	time.Sleep(200 * time.Millisecond)
	resp, body, err := k.post()
	if err != nil {
		t.Fatalf("a request on the reused connection during the linger failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK || body != "whole" {
		t.Fatalf("answered %d %q, want 200 %q", resp.StatusCode, body, "whole")
	}
	// ReadResponse turns Connection: close into resp.Close and removes the header, as a client's transport does.
	if !resp.Close {
		t.Fatal("the answer during the linger did not carry Connection: close")
	}
	if !k.closedByPeer() {
		t.Fatal("the server kept the connection open after answering with Connection: close")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve was still lingering 5s after its last connection closed")
	}
	if took := time.Since(start); took >= 10*time.Second {
		t.Fatalf("serve took %v, the whole linger, though no connection was left", took)
	}
	if n := stops.Load(); n != 1 {
		t.Fatalf("the admitter was stopped %d time(s), want once", n)
	}
}

// TestLingerEndsAtItsBoundAndThenDrains pins the other side: a client that holds a connection without using it cannot
// keep the gateway up past the linger, and the drain then closes that connection.
func TestLingerEndsAtItsBoundAndThenDrains(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const linger = 300 * time.Millisecond
	addr, done, _ := startServeLinger(t, ctx, http.HandlerFunc(answer), 2*time.Second, linger)
	k := dialKeepAlive(t, addr)
	if _, _, err := k.post(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("an idle connection held serve past its linger")
	}
	if took := time.Since(start); took < linger {
		t.Fatalf("serve returned after %v, before its %v linger", took, linger)
	}
	if !k.closedByPeer() {
		t.Fatal("the drain left the idle connection open")
	}
}

// TestHAOverlayGraceCoversTheStop pins the HA overlay's termination grace against every wait it holds.
// The kubelet runs the preStop sleep first and sends SIGTERM after it, then the gateway lingers, drains and runs its
// exit steps; a grace shorter than that sum hands the cut back to the kubelet's SIGKILL.
// It also pins that the overlay lingers at all, because without it a rolling update fails requests on reused
// connections, as gwha-run-2 recorded.
func TestHAOverlayGraceCoversTheStop(t *testing.T) {
	b, err := os.ReadFile("../../config/gateway-ha/deployment-patch.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var d appsv1.Deployment
	if err := yaml.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	p := d.Spec.Template.Spec.TerminationGracePeriodSeconds
	if p == nil {
		t.Fatal("config/gateway-ha/deployment-patch.yaml sets no terminationGracePeriodSeconds")
	}
	if len(d.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("the patch has %d containers, want the gateway alone", len(d.Spec.Template.Spec.Containers))
	}
	c := d.Spec.Template.Spec.Containers[0]
	var preStop time.Duration
	if c.Lifecycle != nil && c.Lifecycle.PreStop != nil && c.Lifecycle.PreStop.Sleep != nil {
		preStop = time.Duration(c.Lifecycle.PreStop.Sleep.Seconds) * time.Second
	}
	if preStop == 0 {
		t.Fatal("the overlay has no preStop sleep, so the Pod leaves the Service's endpoints only after it stops accepting")
	}
	var linger time.Duration
	for _, a := range c.Args {
		if v, ok := strings.CutPrefix(a, "--shutdown-linger="); ok {
			if linger, err = time.ParseDuration(v); err != nil {
				t.Fatalf("--shutdown-linger=%s: %v", v, err)
			}
		}
	}
	if linger <= 0 {
		t.Fatal("the overlay sets no --shutdown-linger, so the drain closes every idle keep-alive connection at the signal")
	}
	if pod, need := time.Duration(*p)*time.Second, preStop+linger+shutdownGrace+exitBudget; need >= pod {
		t.Fatalf("preStop %v + linger %v + shutdownGrace %v + exitBudget %v = %v is not under the pod's grace %v",
			preStop, linger, shutdownGrace, exitBudget, need, pod)
	}
}

// TestLingerKeepsToTheStopDeadline pins that a slow metrics shutdown leaves the linger less time, not more.
// Metrics shut down first, under the one deadline that covers linger and grace, and a scrape still being answered holds
// that shutdown until the deadline.
// A linger timed from its own start would then add its whole length after the deadline, and the stop would outlast
// linger plus grace, which the overlay's termination grace is sized to cover.
func TestLingerKeepsToTheStopDeadline(t *testing.T) {
	const grace, linger = 600 * time.Millisecond, 900 * time.Millisecond
	apiLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	scraping := make(chan struct{})
	hold := make(chan struct{})
	defer close(hold)
	metrics := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(scraping)
		<-hold
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, &http.Server{Handler: http.HandlerFunc(answer)}, apiLn, metrics, metricsLn, grace, linger, func() {})
	}()
	// An idle API connection keeps the linger from ending early, so only the deadline can end it.
	k := dialKeepAlive(t, "http://"+apiLn.Addr().String())
	if _, _, err := k.post(); err != nil {
		t.Fatal(err)
	}
	go func() {
		resp, err := http.Get("http://" + metricsLn.Addr().String() + "/metrics")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-scraping
	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
	// The deadline is linger plus grace from the signal; a quarter of the linger is the scheduling slack allowed.
	if took, bound := time.Since(start), linger+grace+linger/4; took > bound {
		t.Fatalf("serve returned %v after the signal, past linger plus grace (%v) by more than the slack", took, linger+grace)
	}
}
