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

package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The delay each fixture injects.
// It is large against everything else a request does in-process, so a histogram that missed it is told apart from one that caught it by the sum alone.
// The specs hold it only as a lower bound; every upper bound is taken from the order of events, so a loaded runner slows them without failing them (review of #739, item 9).
const injectedDelay = 150 * time.Millisecond

// handlerDone wraps a gateway handler so a spec can wait for it to return.
// The client can finish reading before the handler observes its histograms, so reading them right after the call would race.
func handlerDone(h http.Handler) (http.Handler, <-chan struct{}) {
	done := make(chan struct{}, 1)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		h.ServeHTTP(w, r)
	}), done
}

// awaitHandler waits for the wrapped handler to return.
func awaitHandler(done <-chan struct{}) {
	Eventually(done).WithTimeout(5 * time.Second).Should(Receive())
}

// histogramReading sums the sample count and sum of every series of one family whose labels include want.
//
// It reads the family by name from the registry rather than through a Go variable, so the spec compiles on a tree where the family does not exist yet and fails there on the reading instead.
func histogramReading(name string, want map[string]string) (uint64, float64) {
	families, err := metrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	var count uint64
	var sum float64
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			matched := true
			for k, v := range want {
				if labels[k] != v {
					matched = false
				}
			}
			if matched {
				count += m.GetHistogram().GetSampleCount()
				sum += m.GetHistogram().GetSampleSum()
			}
		}
	}
	return count, sum
}

// histogramDelta is what one request added to a family's series, read as the difference around it.
type histogramDelta struct {
	name  string
	want  map[string]string
	count uint64
	sum   float64
}

func watchHistogram(name string, want map[string]string) *histogramDelta {
	d := &histogramDelta{name: name, want: want}
	d.count, d.sum = histogramReading(name, want)
	return d
}

func (d *histogramDelta) read() (uint64, float64) {
	c, s := histogramReading(d.name, d.want)
	return c - d.count, s - d.sum
}

// clientTimes is what a real HTTP client observed: when it started sending and when the first response byte arrived.
type clientTimes struct {
	start     time.Time
	firstByte time.Duration
}

// sinceStart is the causal upper bound on any interval the gateway measured for this request, read once the handler has returned.
// The client started before the handler's entry, and the handler had returned before this is read, so no gateway interval can exceed it.
func (c clientTimes) sinceStart() float64 { return time.Since(c.start).Seconds() }

// clientCall sends one authenticated request to a live gateway and times it the way a client would.
func clientCall(url string) clientTimes {
	var mu sync.Mutex
	var firstByteAt time.Time
	trace := &httptrace.ClientTrace{GotFirstResponseByte: func() {
		mu.Lock()
		defer mu.Unlock()
		firstByteAt = time.Now()
	}}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
		http.MethodPost, url+"/v1/chat/completions", strings.NewReader(`{"model":"`+testModel+`"}`))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+testKey)
	start := time.Now()
	// A client timeout, so a gateway that never answers fails the spec instead of hanging the suite.
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	Expect(err).NotTo(HaveOccurred())
	_, err = io.Copy(io.Discard, resp.Body)
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.Body.Close()).To(Succeed())
	Expect(resp.StatusCode).To(Equal(http.StatusOK))
	mu.Lock()
	defer mu.Unlock()
	Expect(firstByteAt.IsZero()).To(BeFalse())
	return clientTimes{start: start, firstByte: firstByteAt.Sub(start)}
}

// slowFirstWriter holds the first flush, which is what puts bytes on the socket, as a slow client connection does.
//
// Write is left fast on purpose: a small Write only fills net/http's buffer, so a stamp taken after it would miss the slow socket, and this fixture must catch that.
type slowFirstWriter struct {
	http.ResponseWriter
	once sync.Once
}

func (w *slowFirstWriter) Flush() {
	w.once.Do(func() { time.Sleep(injectedDelay) })
	w.ResponseWriter.(http.Flusher).Flush()
}

// streamingUpstream answers like an engine streaming one event, so the proxy flushes as it does in production.
func streamingUpstream() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {}\n\ndata: [DONE]\n\n")
	}))
}

// Issue #709: the latency series must cover the interval their names claim, from the handler's entry to the first byte the client could receive.
// Each fixture delays exactly one step and checks the delay lands in the histogram that owns it and nowhere it does not belong, against what a real client observed.
var _ = Describe("gateway latency intervals", func() {
	labels := map[string]string{"tenant": testTenant, "model": testModel}

	It("counts a slow policy lookup in first-byte, duration and the policy stage", func() {
		upstream := streamingUpstream()
		defer upstream.Close()
		s := newProxyServer(upstream.URL, 6000)
		s.Client = interceptor.NewClient(s.Client.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*platformv1.GPUQuotaPolicyList); ok {
					time.Sleep(injectedDelay)
				}
				return c.List(ctx, list, opts...)
			},
		})
		h, done := handlerDone(s.Handler())
		gw := httptest.NewServer(h)
		defer gw.Close()

		ttfb := watchHistogram("gpuaas_gateway_time_to_first_byte_seconds", labels)
		duration := watchHistogram("gpuaas_gateway_request_duration_seconds", labels)
		policy := watchHistogram("gpuaas_gateway_pre_proxy_seconds", map[string]string{"stage": "policy"})
		every := watchHistogram("gpuaas_gateway_pre_proxy_seconds", nil)

		seen := clientCall(gw.URL)
		awaitHandler(done)
		bound := seen.sinceStart()

		n, firstByte := ttfb.read()
		Expect(n).To(Equal(uint64(1)))
		Expect(firstByte).To(BeNumerically(">=", injectedDelay.Seconds()),
			"the first-byte timer must start before the policy lookup, or a slow lookup is invisible to it")
		n, whole := duration.read()
		Expect(n).To(Equal(uint64(1)))
		Expect(whole).To(BeNumerically(">=", injectedDelay.Seconds()))
		Expect(firstByte).To(BeNumerically("<=", whole), "the first byte cannot come after the request's end")
		Expect(whole).To(BeNumerically("<=", bound), "a delay counted twice would exceed the time the request really took")

		n, policyTime := policy.read()
		Expect(n).To(Equal(uint64(1)), "the policy stage is observed once per request that reached it")
		Expect(policyTime).To(BeNumerically(">=", injectedDelay.Seconds()))
		_, allStages := every.read()
		Expect(allStages-policyTime).To(BeNumerically("<", injectedDelay.Seconds()),
			"the delay belongs to the policy stage alone, not to a stage before or after it")
	})

	It("keeps a body read the server still allows inside a finite pre-proxy bucket", func() {
		// cmd/gateway's apiReadTimeout lets a request body take up to 60s, so the body stage can run that long (review of #739, item 8).
		// A top bucket below it folds every slow upload into +Inf, where no quantile can say how slow.
		const bodyReadBound = 60 * time.Second
		preProxy.WithLabelValues(stageBody).Observe(bodyReadBound.Seconds())
		families, err := metrics.Registry.Gather()
		Expect(err).NotTo(HaveOccurred())
		var top float64
		for _, f := range families {
			if f.GetName() != "gpuaas_gateway_pre_proxy_seconds" {
				continue
			}
			for _, m := range f.GetMetric() {
				for _, b := range m.GetHistogram().GetBucket() {
					top = max(top, b.GetUpperBound())
				}
			}
		}
		Expect(top).To(BeNumerically(">=", bodyReadBound.Seconds()),
			"the slowest body read the server allows lands only in +Inf")
	})

	It("never reports a first byte later than the request's end", func() {
		// A response never flushed is stamped as the handler returns, and the duration ends there too.
		// Reading the clock twice put that stamp after the duration's end, so the first byte came out later than the whole request (review of #739, item 5).
		s := newProxyServer(refusedURL().String(), 6000)
		ttfb := watchHistogram("gpuaas_gateway_time_to_first_byte_seconds", labels)
		duration := watchHistogram("gpuaas_gateway_request_duration_seconds", labels)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+testModel+`"}`))
		req.Header.Set("Authorization", "Bearer "+testKey)
		s.Handler().ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusBadGateway), "the fixture must take the never-flushed error envelope path")
		Expect(w.Flushed).To(BeFalse())

		n, firstByte := ttfb.read()
		Expect(n).To(Equal(uint64(1)))
		_, whole := duration.read()
		// Each reading is the difference of two cumulative float sums, so equal intervals can differ in the last bits.
		// A nanosecond is far above that rounding error and far below the tens of nanoseconds a second clock read adds, which the spec exists to catch.
		Expect(firstByte).To(BeNumerically("<=", whole+1e-9), "the first byte was stamped after the request had ended")
	})

	It("counts a slow first client flush in first-byte but in no pre-proxy stage", func() {
		upstream := streamingUpstream()
		defer upstream.Close()
		s := newProxyServer(upstream.URL, 6000)
		h, done := handlerDone(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.Handler().ServeHTTP(&slowFirstWriter{ResponseWriter: w}, r)
		}))
		gw := httptest.NewServer(h)
		defer gw.Close()

		ttfb := watchHistogram("gpuaas_gateway_time_to_first_byte_seconds", labels)
		pre := watchHistogram("gpuaas_gateway_pre_proxy_seconds", nil)

		seen := clientCall(gw.URL)
		awaitHandler(done)
		bound := seen.sinceStart()

		n, firstByte := ttfb.read()
		Expect(n).To(Equal(uint64(1)))
		Expect(seen.firstByte).To(BeNumerically(">=", injectedDelay),
			"the fixture must really have held the client's first byte")
		Expect(firstByte).To(BeNumerically(">=", injectedDelay.Seconds()),
			"first byte is stamped after the write reached the client's connection, not before it was attempted")
		Expect(firstByte).To(BeNumerically("<=", bound), "a delay counted twice would exceed the time the request really took")

		n, preTime := pre.read()
		Expect(n).To(BeNumerically(">=", uint64(5)), "every pre-proxy stage ran once")
		Expect(preTime).To(BeNumerically("<", injectedDelay.Seconds()),
			"a slow client write happens after the hand-off and must not inflate the time before it")
	})
})
