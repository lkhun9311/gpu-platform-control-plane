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

// Command loadgen offers an open-loop arrival-rate ramp to a chat completions endpoint and writes one JSON line per
// scheduled request.
//
// It exists for the gateway HA study (docs/superpowers/specs/2026-12-12-gateway-ha-registration.md).
// experiments/gateway-replica-limit/loadgen sends one fixed rate and writes TSV through internal/bench's sender, which
// reports neither the response header time, the gateway's error code nor whether a connection was reused.
// The study's numbers need all three, so this sender is its own, and it keeps that sender's success rule: only a 200
// whose stream ended with data: [DONE] and carried no error object is completed.
//
// Open loop: each request is sent at its scheduled instant whatever earlier requests are doing, so a slow gateway
// cannot lower the offered rate.
// The lag between schedule and send is recorded, because a client that cannot keep up silently turns open loop into
// closed loop, and the scorer refuses a step whose lag says that happened.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The outcomes are a closed vocabulary, so the scorer partitions rows without reading error text.
const (
	outcomeCompleted  = "completed"
	outcomeStreamCut  = "stream_cut"
	outcomeLimited    = "http_429"
	outcome5xx        = "http_5xx"
	outcomeHTTPOther  = "http_other"
	outcomeTimeout    = "timeout"
	outcomeTransport  = "transport"
	outcomeCancelled  = "cancelled"
	outcomeNotStarted = "unsent"
)

// Row is one scheduled request.
// Every time is in milliseconds; the *_unix_ms stamps are wall clock so drill events can be placed against them, and
// the durations come from Go's monotonic clock.
type Row struct {
	Step      int     `json:"step"`
	Rate      float64 `json:"rate"`
	Seq       int     `json:"seq"`
	SchedUnix float64 `json:"sched_unix_ms"`
	SentUnix  float64 `json:"sent_unix_ms"`
	// LagMs is send minus schedule; a large lag means the client, not the gateway, set the pace.
	LagMs float64 `json:"lag_ms"`
	// TTFBMs is when the response headers arrived, -1 when none did.
	TTFBMs float64 `json:"ttfb_ms"`
	// TTFTMs is when the first content frame arrived, -1 when none did.
	TTFTMs float64 `json:"ttft_ms"`
	// LatencyMs is send to the end of the response, -1 for an unsent row.
	LatencyMs float64 `json:"latency_ms"`
	Status    int     `json:"status"`
	Outcome   string  `json:"outcome"`
	// Code is the gateway's machine-readable error code for a refusal, or the in-band error code of a cut stream.
	Code   string `json:"code,omitempty"`
	Done   bool   `json:"done"`
	Reused bool   `json:"conn_reused"`
	// Attempts is how many connections the transport took for this request.
	// The client never retries, so anything above 1 means the transport replayed it and the row is not one attempt.
	Attempts int `json:"attempts"`
	// Frames counts the content frames, and Malformed the data lines that were neither JSON nor [DONE].
	Frames    int `json:"frames"`
	Malformed int `json:"malformed"`
	// ErrPhase says where a failed request stopped: dial (no connection), request (connected, no response headers),
	// body (headers arrived, the stream did not finish), or cancel (the loadgen itself stopped).
	// Request covers both a failed write and a silent upstream, because the transport buffers the write and its trace
	// reports success before the flush that fails.
	ErrPhase  string `json:"err_phase,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	Err       string `json:"err,omitempty"`
}

// Meta is written beside the rows, so the scorer knows what was scheduled even for steps that never ran.
type Meta struct {
	URL         string    `json:"url"`
	Model       string    `json:"model"`
	Rates       []float64 `json:"rates"`
	StepSeconds float64   `json:"step_s"`
	StartUnixMs float64   `json:"start_unix_ms"`
	// StepsRun is how many steps were dispatched; fewer than len(Rates) when the collapse rule stopped the ramp.
	StepsRun     int     `json:"steps_run"`
	StoppedWhy   string  `json:"stopped_why,omitempty"`
	MaxTokens    int     `json:"max_tokens"`
	IgnoreEOS    bool    `json:"ignore_eos,omitempty"`
	Probe        bool    `json:"probe,omitempty"`
	TimeoutS     float64 `json:"timeout_s"`
	Interrupted  bool    `json:"interrupted"`
	RowsWritten  int     `json:"rows_written"`
	RowsExpected int     `json:"rows_expected"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func parseRates(s string) ([]float64, error) {
	var out []float64
	for f := range strings.SplitSeq(s, ",") {
		r, err := strconv.ParseFloat(strings.TrimSpace(f), 64)
		if err != nil || r <= 0 {
			return nil, fmt.Errorf("rate %q is not a positive number", f)
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil, errors.New("no rate given")
	}
	return out, nil
}

func run(args []string, stdout, stderr io.Writer) int {
	// -now prints this Pod's wall clock in milliseconds and exits.
	// The runner stamps each drill event with it, so events and rows are read off one clock.
	if len(args) == 1 && args[0] == "-now" {
		_, _ = fmt.Fprintf(stdout, "%.3f\n", unixMs(time.Now()))
		return 0
	}
	fs := flag.NewFlagSet("loadgen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", "", "chat completions URL")
	key := fs.String("key", "", "API key sent as a bearer token; empty sends none, for a backend reached directly")
	model := fs.String("model", "", "model name in the request body")
	rates := fs.String("rates", "", "comma-separated arrival rates in requests per second, one step each")
	step := fs.Duration("step", 30*time.Second, "how long each step sends for")
	timeout := fs.Duration("timeout", 30*time.Second, "deadline for one request, stream included")
	maxTokens := fs.Int("max-tokens", 16, "max_tokens in the request body")
	ignoreEOS := fs.Bool("ignore-eos", false,
		"ask the engine to ignore its end-of-sequence token, so a real model's stream runs to max_tokens and its length is "+
			"set by the run rather than by what the model chose to answer")
	maxIdle := fs.Int("max-idle-conns", 2048, "idle keep-alive connections kept to the target")
	probe := fs.Bool("probe", false,
		"count a 200 read whole as completed rather than parse a stream, for a -url the engine never sees, such as "+
			"the gateway's /readyz, so a stopping gateway's connection handling can be read at a rate the engine "+
			"could not serve")
	fresh := fs.Bool("fresh-conns", false,
		"open a new connection for every request, "+
			"so a Service spreads requests over its endpoints rather than its few idle connections")
	collapse := fs.Float64("stop-below-completed", 0,
		"stop the ramp after a step whose completed fraction is below this; 0 never stops early")
	var slo stopRule
	fs.Float64Var(&slo.errorRate, "stop-error-rate", 0,
		"stop the ramp after a step whose error rate past the warm-up is above this; 0 never stops on it")
	fs.Float64Var(&slo.ttftP99, "stop-ttft-p99-ms", 0,
		"stop the ramp after a step whose TTFT p99 past the warm-up is above this; 0 never stops on it")
	fs.Float64Var(&slo.lagP99, "stop-lag-p99-ms", 0,
		"stop the ramp after a step whose client lag p99 past the warm-up is above this; 0 never stops on it")
	fs.DurationVar(&slo.warmup, "warmup", 0, "the start of each step the stop rules do not read")
	out := fs.String("out", "", "JSONL file of rows; the metadata goes to the same path with .meta.json")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rs, err := parseRates(*rates)
	if *url == "" || *model == "" || *out == "" || err != nil || *step <= 0 || *timeout <= 0 {
		_, _ = fmt.Fprintln(stderr,
			"loadgen: -url, -model, -out, -rates (positive numbers), a positive -step and -timeout are required", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	f, err := os.Create(*out)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "loadgen:", err)
		return 1
	}
	w := bufio.NewWriterSize(f, 1<<20)
	rows := make(chan Row, 4096)
	var written int
	var writeErr error
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		enc := json.NewEncoder(w)
		for r := range rows {
			if writeErr != nil {
				continue
			}
			if err := enc.Encode(r); err != nil {
				writeErr = err
				continue
			}
			written++
		}
	}()

	client := newClient(*maxIdle, *fresh, (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext)
	req := map[string]any{
		"model": *model, "stream": true, "max_tokens": *maxTokens,
		"messages": []map[string]string{{"role": "user", "content": "hello"}},
	}
	// Only when asked, so every earlier run's request body stays byte for byte what it was.
	if *ignoreEOS {
		req["ignore_eos"] = true
	}
	body, _ := json.Marshal(req)

	meta := Meta{URL: *url, Model: *model, Rates: rs, StepSeconds: step.Seconds(), MaxTokens: *maxTokens,
		IgnoreEOS: *ignoreEOS, Probe: *probe,
		TimeoutS: timeout.Seconds()}
	start := time.Now()
	meta.StartUnixMs = unixMs(start)
	var wg sync.WaitGroup
	stepStart := start
	for si, rate := range rs {
		n := int(rate * step.Seconds())
		meta.RowsExpected += n
		interval := time.Duration(float64(time.Second) / rate)
		var mu sync.Mutex
		completed, finished := 0, 0
		var tally stepTally
		scoredFrom := stepStart.Add(slo.warmup)
		var stepWG sync.WaitGroup
		for i := range n {
			at := stepStart.Add(time.Duration(i) * interval)
			if !waitUntil(ctx, at) {
				rows <- Row{Step: si, Rate: rate, Seq: i, SchedUnix: unixMs(at), SentUnix: -1, LagMs: -1, TTFBMs: -1,
					TTFTMs: -1, LatencyMs: -1, Outcome: outcomeNotStarted}
				continue
			}
			wg.Add(1)
			stepWG.Add(1)
			go func(si, i int, at time.Time) {
				defer wg.Done()
				defer stepWG.Done()
				r := send(ctx, client, *url, *key, body, *timeout, *probe)
				r.Step, r.Rate, r.Seq = si, rate, i
				r.SchedUnix = unixMs(at)
				r.LagMs = ms(r.sentAt.Sub(at))
				rows <- r.Row
				mu.Lock()
				finished++
				if r.Outcome == outcomeCompleted {
					completed++
				}
				if !at.Before(scoredFrom) {
					tally.add(r.Row)
				}
				mu.Unlock()
			}(si, i, at)
		}
		meta.StepsRun = si + 1
		stepStart = stepStart.Add(time.Duration(n) * interval)
		if ctx.Err() != nil {
			break
		}
		// The collapse rule needs the step's answers, so the next step waits for them; its schedule starts after.
		if (*collapse > 0 || slo.enabled()) && si < len(rs)-1 {
			stepWG.Wait()
			stepStart = time.Now()
			mu.Lock()
			frac := float64(completed) / float64(max(finished, 1))
			why := slo.broken(&tally)
			mu.Unlock()
			if meta.StoppedWhy = stopReason(si, rate, frac, *collapse, why); meta.StoppedWhy != "" {
				break
			}
		}
	}
	wg.Wait()
	close(rows)
	<-writerDone
	meta.Interrupted = ctx.Err() != nil
	meta.RowsWritten = written
	if err := errors.Join(writeErr, w.Flush(), f.Close()); err != nil {
		_, _ = fmt.Fprintln(stderr, "loadgen: writing rows:", err)
		return 1
	}
	mb, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(strings.TrimSuffix(*out, ".jsonl")+".meta.json", append(mb, '\n'), 0o644); err != nil {
		_, _ = fmt.Fprintln(stderr, "loadgen: writing meta:", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "steps_run=%d rows=%d stopped=%q interrupted=%t\n",
		meta.StepsRun, written, meta.StoppedWhy, meta.Interrupted)
	if meta.Interrupted {
		return 130
	}
	return 0
}

// waitUntil sleeps until at, and reports whether the run may still send.
// A request whose slot comes after a cancel is recorded as not started rather than sent late.
func waitUntil(ctx context.Context, at time.Time) bool {
	if d := time.Until(at); d > 0 {
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
	return ctx.Err() == nil
}

// stopReason names why the ramp stops after step si, or is empty when it goes on.
// The collapse rule is read first, so a step that both collapsed and broke the SLO is reported as collapsed, as before.
func stopReason(si int, rate, frac, collapse float64, sloBroken string) string {
	if collapse > 0 && frac < collapse {
		return fmt.Sprintf("step %d at %g/s completed %.4f of its requests, below %g", si, rate, frac, collapse)
	}
	if sloBroken != "" {
		return fmt.Sprintf("step %d at %g/s: %s", si, rate, sloBroken)
	}
	return ""
}

type sent struct {
	Row
	sentAt time.Time
}

// newClient builds the loadgen's client; dial is a parameter so a test can fail a connection where it chooses.
func newClient(maxIdle int, fresh bool, dial func(context.Context, string, string) (net.Conn, error)) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dial,
			DisableKeepAlives:   fresh,
			MaxIdleConns:        maxIdle,
			MaxIdleConnsPerHost: maxIdle,
			// No cap on open connections: a cap makes a send wait for a free one, which is closed loop.
			MaxConnsPerHost:    0,
			IdleConnTimeout:    90 * time.Second,
			DisableCompression: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// send makes one request and classifies it.
// The result is named so the deferred stamp of the latency and the reuse lands in what is returned.
// With probe a 200 whose body was read whole is completed, because the probe's target answers plain text, not a stream.
// The probe sends the same POST with the same body as a chat request, because Go's transport resends a GET, or a POST
// with no body, on its own when a reused connection turns out closed, and that resend would hide the very failure the
// probe exists to count.
func send(
	ctx context.Context, client *http.Client, url, key string, body []byte, timeout time.Duration, probe bool,
) (r sent) {
	r = sent{}
	r.TTFBMs, r.TTFTMs = -1, -1
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// The trace callbacks run on the transport's goroutines, so what they record is read under mu.
	var mu sync.Mutex
	var reused bool
	attempts := 0
	trace := &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) {
			mu.Lock()
			attempts++
			reused = i.Reused
			mu.Unlock()
		},
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(reqCtx, trace), http.MethodPost, url,
		bytes.NewReader(body))
	if err != nil {
		r.sentAt = time.Now()
		r.SentUnix, r.Outcome, r.Err, r.LatencyMs = unixMs(r.sentAt), outcomeTransport, err.Error(), 0
		return r
	}
	// bytes.NewReader gives the request a GetBody, and with one Go's transport silently resends a request whose write
	// to a reused connection failed before any byte left; the study registers a client that never retries.
	req.GetBody = nil
	phase := func(stage string) string {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case ctx.Err() != nil:
			return "cancel"
		case attempts == 0:
			return "dial"
		}
		return stage
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	r.sentAt = time.Now()
	r.SentUnix = unixMs(r.sentAt)
	resp, err := client.Do(req)
	defer func() {
		r.LatencyMs = ms(time.Since(r.sentAt))
		mu.Lock()
		r.Reused, r.Attempts = reused, attempts
		mu.Unlock()
	}()
	if err != nil {
		r.Outcome, r.Err, r.ErrPhase = errOutcome(ctx, reqCtx, err), short(err.Error()), phase("request")
		return r
	}
	defer func() { _ = resp.Body.Close() }()
	r.TTFBMs = ms(time.Since(r.sentAt))
	r.Status = resp.StatusCode
	r.RequestID = resp.Header.Get("X-Request-Id")
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		r.Code = errorCode(b)
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			r.Outcome = outcomeLimited
		case resp.StatusCode >= 500:
			r.Outcome = outcome5xx
		default:
			r.Outcome = outcomeHTTPOther
		}
		return r
	}
	if probe {
		if _, readErr := io.Copy(io.Discard, resp.Body); readErr != nil {
			r.Outcome, r.Err, r.ErrPhase = outcomeStreamCut, short(readErr.Error()), phase("body")
			return r
		}
		r.Outcome = outcomeCompleted
		return r
	}
	st, readErr := readStream(resp.Body, func() {
		if r.TTFTMs < 0 {
			r.TTFTMs = ms(time.Since(r.sentAt))
		}
	})
	r.Done, r.Code, r.Frames, r.Malformed = st.done, st.code, st.frames, st.malformed
	switch {
	case readErr != nil && (reqCtx.Err() != nil || isTimeout(readErr)):
		r.Outcome, r.Err, r.ErrPhase = errOutcome(ctx, reqCtx, readErr), short(readErr.Error()), phase("body")
	case st.complete() && readErr == nil:
		r.Outcome = outcomeCompleted
	default:
		r.Outcome = outcomeStreamCut
		r.Err = short(strings.TrimSpace(st.errText + " " + errText(readErr)))
		if readErr != nil {
			r.ErrPhase = phase("body")
		}
	}
	return r
}

// stream is what readStream saw.
// sawError is sticky and does not depend on the error's text, because an error object with an empty message is still
// an error frame, and the registration counts any error frame as a failed request.
type stream struct {
	done, sawError    bool
	frames, malformed int
	errText, code     string
}

// complete is the success rule: [DONE] arrived, no error frame and no malformed frame came, and at least one content
// frame did, so a stream that ends at once with [DONE] is not a completed answer.
func (s stream) complete() bool { return s.done && !s.sawError && s.malformed == 0 && s.frames > 0 }

// readStream reads an SSE body to its end, calling first on the first frame that carries content.
// It reports what the stream held and the read error.
//
// [DONE] counts only as a whole event: its line ended, a blank line closed the event, and nothing but blank lines
// came after it.
// A body cut inside that event, or one that went on sending after it, did not end the way a finished answer ends.
func readStream(body io.Reader, first func()) (st stream, err error) {
	br := bufio.NewReaderSize(body, 16*1024)
	// doneLine is set by a whole [DONE] line and cleared by the next line, which decides whether the event closed.
	doneLine := false
	for {
		line, rerr := br.ReadBytes('\n')
		whole := bytes.HasSuffix(line, []byte("\n"))
		blank := len(bytes.TrimRight(line, "\r\n")) == 0
		switch {
		case doneLine:
			doneLine = false
			st.done = whole && blank
		case st.done && len(line) > 0 && !blank:
			st.done = false
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			payload := bytes.TrimSpace(line[len("data:"):])
			if string(payload) == "[DONE]" {
				doneLine = whole
			} else {
				var ev struct {
					Error *struct {
						Code    any    `json:"code"`
						Message string `json:"message"`
					} `json:"error"`
					Choices []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
					} `json:"choices"`
				}
				switch {
				case json.Unmarshal(payload, &ev) != nil:
					st.malformed++
				case ev.Error != nil:
					st.sawError = true
					st.errText = ev.Error.Message
					if ev.Error.Code != nil {
						st.code = fmt.Sprint(ev.Error.Code)
					}
				case len(ev.Choices) > 0 && ev.Choices[0].Delta.Content != "":
					st.frames++
					first()
				}
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return st, nil
			}
			return st, rerr
		}
	}
}

// errorCode is the gateway's {"error":{"code":...}} code, empty when the body is not that shape.
func errorCode(b []byte) string {
	var e struct {
		Error struct {
			Code any `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &e) != nil || e.Error.Code == nil {
		return ""
	}
	return fmt.Sprint(e.Error.Code)
}

// errOutcome tells a request the loadgen abandoned from one whose own deadline passed and from a transport failure.
func errOutcome(run, req context.Context, err error) string {
	switch {
	case run.Err() != nil:
		return outcomeCancelled
	case req.Err() != nil || errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
		return outcomeTimeout
	}
	return outcomeTransport
}

// isTimeout is the net.Error timeout contract, which a dial's own timeout meets without being the request's deadline.
// Before it was read, the same dial i/o timeout landed under timeout or transport depending on which fired first.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func short(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

// stopRule ends a ramp once a step has shown what the scorer would read from it, so the ladder can reach far past an
// arm's ceiling without spending the time of every step above it.
// It reads the same population the scorer does: rows scheduled after the warm-up, errors being anything not completed,
// TTFT over completed rows, lag over sent rows, and nearest-rank percentiles.
type stopRule struct {
	errorRate, ttftP99, lagP99 float64
	warmup                     time.Duration
}

func (s stopRule) enabled() bool { return s.errorRate > 0 || s.ttftP99 > 0 || s.lagP99 > 0 }

// broken names the first rule the step broke, or returns empty when it broke none.
func (s stopRule) broken(t *stepTally) string {
	if t.n == 0 {
		return ""
	}
	if er := float64(t.errors) / float64(t.n); s.errorRate > 0 && er > s.errorRate {
		return fmt.Sprintf("error rate %.6f above %g", er, s.errorRate)
	}
	if p := nearestRank(t.ttft, 99); s.ttftP99 > 0 && (math.IsNaN(p) || p > s.ttftP99) {
		return fmt.Sprintf("TTFT p99 %.3f ms above %g ms", p, s.ttftP99)
	}
	if p := nearestRank(t.lag, 99); s.lagP99 > 0 && p > s.lagP99 {
		return fmt.Sprintf("client lag p99 %.3f ms above %g ms", p, s.lagP99)
	}
	return ""
}

// stepTally is one step's rows past the warm-up, as the stop rules read them.
type stepTally struct {
	n, errors int
	ttft, lag []float64
}

func (t *stepTally) add(r Row) {
	t.n++
	if r.Outcome != outcomeCompleted {
		t.errors++
	} else if r.TTFTMs >= 0 {
		t.ttft = append(t.ttft, r.TTFTMs)
	}
	if r.Outcome != outcomeNotStarted {
		t.lag = append(t.lag, r.LagMs)
	}
}

// nearestRank is the scorer's percentile, NaN for no values.
func nearestRank(v []float64, p float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	s := slices.Clone(v)
	slices.Sort(s)
	return s[max(0, int(math.Ceil(p/100*float64(len(s))))-1)]
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func unixMs(t time.Time) float64 { return float64(t.UnixMicro()) / 1000 }
