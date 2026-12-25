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

// Command loadgen drives the SLO autoscaling lab from inside the cluster.
//
//	loadgen idle                                   blocks, so the Pod stays up for kubectl exec
//	loadgen run --url U --phases 60s:1,120s:6      open-loop streams, one JSON line per request
//	loadgen admin --ips a,b --port 8080 --metrics down|up
//
// Arrivals are evenly spaced within a phase, so two runs of one profile offer the same requests.
// It sends through one pooled Transport with keep-alive, as the gateway does.
// So a drain is tested against reused connections too.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type phase struct {
	dur  time.Duration
	rate float64
}

func parsePhases(s string) ([]phase, error) {
	var out []phase
	for part := range strings.SplitSeq(s, ",") {
		d, r, ok := strings.Cut(part, ":")
		if !ok {
			return nil, fmt.Errorf("phase %q is not DURATION:RATE", part)
		}
		dur, err := time.ParseDuration(d)
		if err != nil {
			return nil, err
		}
		rate, err := strconv.ParseFloat(r, 64)
		if err != nil || rate < 0 {
			return nil, fmt.Errorf("phase %q has a bad rate", part)
		}
		out = append(out, phase{dur, rate})
	}
	return out, nil
}

// record is one request's outcome.
// broken is a request that did not end with the stream's [DONE].
// That is a refused connection, a non-200, or a stream cut short.
type record struct {
	ID        int     `json:"id"`
	Phase     int     `json:"phase"`
	Start     float64 `json:"start"`
	FirstByte float64 `json:"first_byte_s"`
	End       float64 `json:"end"`
	Status    int     `json:"status"`
	Chunks    int     `json:"chunks"`
	Done      bool    `json:"done"`
	Err       string  `json:"err,omitempty"`
}

func unix(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

func send(client *http.Client, url string, id, ph int) record {
	start := time.Now()
	rec := record{ID: id, Phase: ph, Start: unix(start)}
	defer func() { rec.End = unix(time.Now()) }()
	body := []byte(`{"model":"stub","prompt":"x","stream":true}`)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		rec.Err = err.Error()
		return rec
	}
	req.Header.Set("Content-Type", "application/json")
	// bytes.NewReader gives the request a GetBody.
	// With one, Go's transport resends by itself a request whose write to a reused connection failed.
	// The registration counts a refused connection as a broken request, so one must not hide behind a second attempt.
	req.GetBody = nil
	resp, err := client.Do(req)
	if err != nil {
		rec.Err = err.Error()
		rec.End = unix(time.Now())
		return rec
	}
	defer func() { _ = resp.Body.Close() }()
	rec.Status = resp.StatusCode
	br := bufio.NewReader(resp.Body)
	for {
		line, err := br.ReadString('\n')
		if strings.HasPrefix(line, "data: ") {
			if rec.Chunks == 0 && !rec.Done {
				rec.FirstByte = time.Since(start).Seconds()
			}
			if strings.TrimSpace(line) == "data: [DONE]" {
				rec.Done = true
			} else {
				rec.Chunks++
			}
		}
		if err != nil {
			if err != io.EOF {
				rec.Err = err.Error()
			}
			break
		}
	}
	rec.End = unix(time.Now())
	return rec
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	url := fs.String("url", "", "stream endpoint")
	phasesFlag := fs.String("phases", "", "DURATION:RATE,... in requests per second")
	keepAlive := fs.Bool("keepalive", true,
		"reuse connections; off dials one per request, so the Service spreads every request")
	_ = fs.Parse(args)
	phases, err := parsePhases(*phasesFlag)
	if err != nil {
		return err
	}
	tr := &http.Transport{MaxIdleConnsPerHost: 600, IdleConnTimeout: 90 * time.Second, DisableKeepAlives: !*keepAlive}
	client := &http.Client{Transport: tr, Timeout: 120 * time.Second}
	out := json.NewEncoder(os.Stdout)
	var mu sync.Mutex
	emit := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		_ = out.Encode(v)
	}
	var wg sync.WaitGroup
	id := 0
	for i, p := range phases {
		begin := time.Now()
		emit(map[string]any{"phase": i, "start": unix(begin), "dur_s": p.dur.Seconds(), "rate": p.rate})
		if p.rate == 0 {
			time.Sleep(p.dur)
			continue
		}
		gap := time.Duration(float64(time.Second) / p.rate)
		for next := begin; next.Sub(begin) < p.dur; next = next.Add(gap) {
			time.Sleep(time.Until(next))
			wg.Add(1)
			go func(id, ph int) {
				defer wg.Done()
				emit(send(client, *url, id, ph))
			}(id, i)
			id++
		}
		time.Sleep(time.Until(begin.Add(p.dur)))
	}
	wg.Wait()
	emit(map[string]any{"end": unix(time.Now()), "requests": id})
	return nil
}

func admin(args []string) error {
	fs := flag.NewFlagSet("admin", flag.ExitOnError)
	ips := fs.String("ips", "", "comma-separated engine Pod IPs")
	port := fs.Int("port", 8080, "engine port")
	state := fs.String("metrics", "", "down or up")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for ip := range strings.SplitSeq(*ips, ",") {
		u := fmt.Sprintf("http://%s:%d/admin?metrics=%s", ip, *port, *state)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
		}
		fmt.Printf("%s metrics %s\n", ip, *state)
	}
	return nil
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: loadgen idle|run|admin ...")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "idle":
		// A bare select{} with no other goroutine is a deadlock the runtime aborts, so this waits on a signal instead.
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
		<-stop
	case "run":
		err = run(os.Args[2:])
	case "admin":
		err = admin(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
