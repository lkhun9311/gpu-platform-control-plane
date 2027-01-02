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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

// storeWith answers every question with the counts of one gateway Pod, whose numbers go to 100.
func storeWith(t *testing.T, held int) string {
	now := time.Now().UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if held < 0 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if held > 0 {
			_, _ = fmt.Fprintf(w, `{"pod":"gw-0","log_writer":"w","since":%q,"until":%q,"first":"1","last":"100","held":"%d","closed":"0","asked":"%d"}`+"\n",
				now.Add(-5*time.Minute).Format(time.RFC3339Nano), now.Add(-35*time.Second).Format(time.RFC3339Nano), held, now.UnixNano())
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestLogCheckOnce holds the exit status, which is what a script reads.
//
// Mutations that turn a case red: exit 0 with a gap; call an empty store, or one that does not answer, whole.
func TestLogCheckOnce(t *testing.T) {
	for _, c := range []struct {
		held int
		fail bool
		says string
	}{
		{100, false, "no line of 1 gateway Pods is missing"},
		{93, true, `7 lines that gateway Pod "gw-0" wrote`},
		{0, true, "holds no numbered line"},
		{-1, true, "it answered 502"},
	} {
		var out bytes.Buffer
		err := checkLogs(context.Background(), &out, []string{"-logs-url", storeWith(t, c.held)})
		if (err != nil) != c.fail || !strings.Contains(out.String()+fmt.Sprint(err), c.says) {
			t.Errorf("%d held: %v\n%s", c.held, err, out.String())
		}
	}
	for _, args := range [][]string{nil, {"-logs-url", "http://x", "-window", "1m"}, {"-logs-url", "http://x", "-interval", "0s"}} {
		if err := checkLogs(context.Background(), io.Discard, args); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
}

// TestLogCheckMetrics holds the names and the values that config/prometheus/gateway_rules.yaml reads.
//
// Mutations that turn this red: keep a Pod that is gone; count a gap without a number as none; let silence count as lines.
func TestLogCheckMetrics(t *testing.T) {
	c := newLogCheck("gw")
	at := time.Unix(1000, 0)
	c.take(map[string]incident.PodLines{"old": {Newest: at}}, at)
	c.take(map[string]incident.PodLines{
		"a": {Newest: at, Gaps: []incident.LineGap{{From: at, To: at, Lines: 7}, {To: at}}},
		"b": {Newest: at, Gaps: []incident.LineGap{{From: at}}},
	}, at)
	want := `
# HELP gpuaas_log_check_lines_missing Gateway request lines whose numbers show that they were written and that the log store does not hold, in the window that is looked at.
# TYPE gpuaas_log_check_lines_missing gauge
gpuaas_log_check_lines_missing{namespace="gw",pod="a"} 8
gpuaas_log_check_lines_missing{namespace="gw",pod="b"} 0
# HELP gpuaas_log_check_silent 1 when a process of this gateway Pod stopped appearing in the log store without saying that it ended.
# TYPE gpuaas_log_check_silent gauge
gpuaas_log_check_silent{namespace="gw",pod="a"} 0
gpuaas_log_check_silent{namespace="gw",pod="b"} 1
# HELP gpuaas_log_check_newest_line_timestamp_seconds Time of the newest numbered line the log store holds of this gateway Pod.
# TYPE gpuaas_log_check_newest_line_timestamp_seconds gauge
gpuaas_log_check_newest_line_timestamp_seconds{namespace="gw",pod="a"} 1000
gpuaas_log_check_newest_line_timestamp_seconds{namespace="gw",pod="b"} 1000
# HELP gpuaas_log_check_last_success_timestamp_seconds When the last question was asked that the log store answered, and 0 if it never did.
# TYPE gpuaas_log_check_last_success_timestamp_seconds gauge
gpuaas_log_check_last_success_timestamp_seconds 1000
`
	if err := testutil.GatherAndCompare(c, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

// Every scrape shows the number and the time of one answer, whatever is taken meanwhile.
//
// Mutation that turns this red: store the registry before the gauges are set.
func TestLogCheckIsScrapedAsOneAnswer(t *testing.T) {
	c := newLogCheck("gw")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
				c.take(map[string]incident.PodLines{"a": {Gaps: []incident.LineGap{{To: time.Unix(1, 0), Lines: int64(i)}}}}, time.Unix(int64(i), 0))
			}
		}
	})
	for range 20000 {
		families, err := c.Gather()
		if err != nil {
			t.Error(err)
			break
		}
		got := map[string]float64{}
		for _, f := range families {
			got[f.GetName()] = f.GetMetric()[0].GetGauge().GetValue()
		}
		if missing, at := got["gpuaas_log_check_lines_missing"], got["gpuaas_log_check_last_success_timestamp_seconds"]; missing != at {
			t.Errorf("one scrape shows the number of answer %v and the time of answer %v", missing, at)
			break
		}
	}
	close(stop)
	wg.Wait()
}

// Mutation that turns this red: take the time after the answer.
func TestLogCheckShowsWhenItAsked(t *testing.T) {
	const slow = 300 * time.Millisecond
	store := storeWith(t, 90)
	var answered atomic.Int64
	delayed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(slow)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		req, err := http.NewRequest(r.Method, store+r.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			t.Error(err)
			return
		}
		req.Header = r.Header
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		answered.CompareAndSwap(0, time.Now().UnixMilli())
		_, _ = io.Copy(w, resp.Body)
	}))
	defer delayed.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	// One question only, so the metric is of the answer that is timed here.
	go func() {
		done <- checkLogs(ctx, io.Discard, []string{"-logs-url", delayed.URL, "-listen", addr, "-interval", "1h"})
	}()
	shown := 0.0
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && shown == 0; time.Sleep(20 * time.Millisecond) {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		for line := range strings.Lines(string(b)) {
			if v, ok := strings.CutPrefix(line, "gpuaas_log_check_last_success_timestamp_seconds "); ok {
				shown, _ = strconv.ParseFloat(strings.TrimSpace(v), 64)
			}
		}
	}
	if late := float64(answered.Load())/1000 - shown; shown == 0 || late < slow.Seconds()*0.9 {
		t.Errorf("the check shows a time %.3f s before the answer, want at least %v", late, slow)
	}
	stop()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}

// Mutation that turns this red: move last_success on when the store did not answer.
func TestLogCheckServes(t *testing.T) {
	for held, want := range map[int]string{90: `gpuaas_log_check_lines_missing{namespace="gpu-platform-control-plane-system",pod="gw-0"} 10`, -1: "gpuaas_log_check_last_success_timestamp_seconds 0\n"} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		_ = l.Close()
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- checkLogs(ctx, io.Discard, []string{"-logs-url", storeWith(t, held), "-listen", addr, "-interval", "10ms"})
		}()
		got := ""
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && !strings.Contains(got, want); time.Sleep(20 * time.Millisecond) {
			if resp, err := http.Get("http://" + addr + "/metrics"); err == nil {
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				got = string(b)
			}
		}
		if !strings.Contains(got, want) {
			t.Errorf("want %q in\n%s", want, got)
		}
		stop()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}
}
