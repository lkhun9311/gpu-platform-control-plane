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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// lineBuffer is where both loggers write in these tests, as both write to stderr in the process.
type lineBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lineBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lineBuffer) lines() (string, []map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	raw := l.b.String()
	var out []map[string]any
	for line := range strings.Lines(raw) {
		m := map[string]any{}
		ExpectWithOffset(1, json.Unmarshal([]byte(line), &m)).To(Succeed(), line)
		// The one line of the process itself; "the numbers of the request lines" below reads it.
		if m["msg"] != LogOpened {
			out = append(out, m)
		}
	}
	return raw, out
}

var _ = Describe("the lines of one request", func() {
	const (
		prompt = "PLANTED-PROMPT-7f3a"
		answer = "PLANTED-ANSWER-91bc"
		frame  = "data: {\"choices\":[{\"delta\":{\"content\":\"" + answer + "\"}}]}\n\n"
	)
	var buf *lineBuffer
	var store *usage.Store
	serve := func(backends ...string) *httptest.Server {
		buf = &lineBuffer{}
		var err error
		store, err = usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
		Expect(err).NotTo(HaveOccurred())
		rec := usage.NewRecorder(store, 64, nil, nil)
		s := newAdmissionServer("", tierStandard, AdmissionOff, nil)
		// With no backend given the model is looked up as in the process, and nobody serves it.
		if len(backends) > 0 {
			var urls []*url.URL
			for _, b := range backends {
				u, err := url.Parse(b)
				Expect(err).NotTo(HaveOccurred())
				urls = append(urls, u)
			}
			s.backendsOverride = func(string) []*url.URL { return urls }
		}
		s.TracerProvider = sdktrace.NewTracerProvider()
		s.RecordUsage(&UsageLedger{Store: store, Recorder: rec})
		s.LogRequests(buf)
		gw := httptest.NewUnstartedServer(s.Handler())
		// The process logger as the overlay runs it, JSON with no sampling to hide a line from the check.
		gw.Config.BaseContext = func(net.Listener) context.Context {
			return log.IntoContext(context.Background(), zap.New(zap.WriteTo(buf), zap.JSONEncoder(), zap.UseDevMode(true)))
		}
		gw.Start()
		DeferCleanup(func() { gw.Close(); rec.Close(); _ = store.Close() })
		return gw
	}
	send := func(gw *httptest.Server, key, model string) {
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"` + prompt + `"}],"stream":true}`
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Request-Id", "req-1")
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	// finished waits for the last line, which is written as the handler unwinds.
	finished := func() (string, []map[string]any) {
		Eventually(func() string { raw, _ := buf.lines(); return raw }).Should(ContainSubstring(LogFinished))
		return buf.lines()
	}
	// clean holds every line, of both loggers, to the two rules: the identifiers are there and the content is not.
	clean := func(raw string, lines []map[string]any, keys ...string) {
		for _, secret := range append([]string{prompt, answer}, keys...) {
			ExpectWithOffset(1, raw).NotTo(ContainSubstring(secret))
		}
		for _, l := range lines {
			ExpectWithOffset(1, l).To(HaveKeyWithValue(LogRequestID, "req-1"))
			ExpectWithOffset(1, l[LogEntryID]).NotTo(BeEmpty())
			ExpectWithOffset(1, l[LogTraceID]).To(HaveLen(32))
		}
	}

	It("names the request, the entry, the trace and the tenant, and joins the usage row", func() {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame + "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"))
		}))
		DeferCleanup(up.Close)
		send(serve(up.URL), testKey, testModel)
		raw, lines := finished()
		clean(raw, lines, testKey)
		Expect(lines).To(HaveLen(3))
		for i, msg := range []string{LogAccepted, LogForwarded, LogFinished} {
			Expect(lines[i]).To(HaveKeyWithValue("msg", msg))
			Expect(lines[i]).To(HaveKeyWithValue(LogTenant, testTenant))
		}
		Expect(lines[2]).To(And(HaveKeyWithValue("status", 200.0), HaveKeyWithValue("cut_short", ""), HaveKeyWithValue("forwarded", true)))
		Eventually(func() []usage.ExportedRecord {
			p, err := store.After(context.Background(), 0, 10)
			Expect(err).NotTo(HaveOccurred())
			return p.Records
		}).Should(HaveLen(1))
		p, _ := store.After(context.Background(), 0, 10)
		Expect(p.Records[0].EntryID).To(Equal(lines[0][LogEntryID]))
		Expect(p.Records[0].TraceID).To(Equal(lines[0][LogTraceID]))
	})

	// Mutation that turns this red: put the id on the lines, or the hash in the header, or the id as sent nowhere.
	It("gives the caller and the engine the id as sent, and stores its hash when it is not a plain one", func() {
		const id = "PLANTED TEXT in an id"
		got := make(chan string, 1)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got <- r.Header.Get("X-Request-Id")
			_, _ = w.Write([]byte(`{}`))
		}))
		DeferCleanup(up.Close)
		gw := serve(up.URL)
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+testModel+`","messages":[]}`))
		req.Header.Set("Authorization", "Bearer "+testKey)
		req.Header.Set("X-Request-Id", id)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		Expect(resp.Header.Get("X-Request-Id")).To(Equal(id))
		Expect(<-got).To(Equal(id))
		raw, lines := finished()
		Expect(raw).NotTo(ContainSubstring("PLANTED TEXT"))
		for _, l := range lines {
			Expect(l).To(HaveKeyWithValue(LogRequestID, StoredRequestID(id)))
		}
	})

	It("says why a stream was cut, and an engine's error text stays out", func() {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame))
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}))
		DeferCleanup(up.Close)
		send(serve(up.URL), testKey, testModel)
		raw, lines := finished()
		clean(raw, lines, testKey)
		Expect(lines[len(lines)-1]).To(HaveKeyWithValue("cut_short", cutShortUpstream))
	})

	It("puts the same identifiers on the process logger's lines", func() {
		up := httptest.NewServer(nil)
		up.Close()
		send(serve(up.URL), testKey, testModel)
		raw, lines := finished()
		clean(raw, lines, testKey)
		Expect(raw).To(ContainSubstring("upstream request failed"))
		Expect(strings.Count(raw, `"`+LogTenant+`":"`+testTenant+`"`)).To(Equal(len(lines)))
	})

	// A caller can send a prompt as a model name, so the name stays in the Pod's own log and under a key the store drops.
	It("writes a model name nobody serves only where the store does not keep it", func() {
		send(serve(), testKey, prompt)
		raw, lines := finished()
		Expect(raw).To(ContainSubstring("no backend for model"))
		Expect(strings.Count(raw, prompt)).To(Equal(1))
		Expect(raw).To(ContainSubstring(`"requested_model":"` + prompt + `"`))
		Expect(lines[len(lines)-1]).To(HaveKeyWithValue("forwarded", false))
	})

	It("names the backend that answered when the first could not be reached", func() {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) }))
		DeferCleanup(up.Close)
		send(serve(refusingURL, up.URL), testKey, testModel)
		_, lines := finished()
		Expect(lines[1]).To(HaveKeyWithValue("backend", "127.0.0.1:1"))
		last := lines[len(lines)-1]
		Expect(last).To(And(HaveKeyWithValue("msg", LogFinished), HaveKeyWithValue("status", 200.0), HaveKeyWithValue("backend", strings.TrimPrefix(up.URL, "http://"))))
	})

	It("records a refused credential without the credential or a tenant", func() {
		send(serve(refusingURL), "PLANTED-KEY-55d0", testModel)
		raw, lines := finished()
		clean(raw, lines, "PLANTED-KEY-55d0")
		Expect(lines).To(HaveLen(1))
		Expect(lines[0]).To(And(HaveKeyWithValue("status", 401.0), HaveKeyWithValue(LogTenant, "")))
	})
})

var _ = Describe("what an unauthenticated request can store", func() {
	// Mutation that turns this red: keep an id for being short enough, or for its characters alone.
	It("knows every pattern the collector masks", func() {
		b, err := os.ReadFile("../../config/incident-logs/collector-config.yaml")
		Expect(err).NotTo(HaveOccurred())
		found := regexp.MustCompile(`"(\(\?i\)[^"]*)", "\[masked\]"`).FindAllStringSubmatch(string(b), -1)
		Expect(found).To(HaveLen(2))
		for _, m := range found {
			Expect(strings.ReplaceAll(m[1], `\\`, `\`)).To(Equal(MaskedInLogs))
		}
	})

	// Mutation that turns this red: keep one of the two keys.
	It("keeps neither a picker's words nor a model name nobody serves", func() {
		b, err := os.ReadFile("../../config/incident-logs/collector-config.yaml")
		Expect(err).NotTo(HaveOccurred())
		kept := regexp.MustCompile(`keep_keys\(attributes, \[([^\]]*)\]\)`).FindAllStringSubmatch(string(b), -1)
		Expect(kept).NotTo(BeEmpty())
		for _, k := range kept {
			Expect(k[1]).NotTo(Or(ContainSubstring("picker_cause"), ContainSubstring("requested_model")))
		}
	})

	It("keeps a short plain id and hashes any other", func() {
		for _, id := range []string{"req-1", "4bf92f3577b34da6a3ce929d0e0e4736", "3f2b8c1e-7d7e-4c56-9a1b-0c2d3e4f5a6b", strings.Repeat("a", 64)} {
			Expect(StoredRequestID(id)).To(Equal(id))
		}
		for _, id := range []string{"", "two words", "a\nb", "a/b", "sha256:ab", "한글", strings.Repeat("a", 65), "a\xff"} {
			Expect(StoredRequestID(id)).To(MatchRegexp("^sha256:[0-9a-f]{64}$"), id)
		}
		for _, id := range []string{"gpk_test", "job-GPK_1", "eyJhbGci.eyJzdWIi.c2ln"} {
			Expect(StoredRequestID(id)).To(MatchRegexp("^sha256:[0-9a-f]{64}$"), id)
		}
		// These only look like one, and the collector leaves them.
		for _, id := range []string{"gpk_", "gpk-1", "eyJhbGci"} {
			Expect(StoredRequestID(id)).To(Equal(id))
		}
		Expect(StoredRequestID("two words")).NotTo(Equal(StoredRequestID("two  words")))
	})

	// Mutation that turns this red: write the finish line of a request without a tenant whatever the limiter says.
	It("writes a bounded number of lines without a tenant, counts the rest, and says so in the lines", func() {
		buf := &lineBuffer{}
		s := &Server{}
		s.LogRequests(buf)
		before := testutil.ToFloat64(requestLinesWithheld)
		const sent = 10 * requestBurst
		for range sent {
			handleOnce(s, "", false)
		}
		finished, _, told := byMessage(buf)
		Expect(finished).To(And(BeNumerically(">=", requestBurst), BeNumerically("<", 2*requestBurst)))
		Expect(testutil.ToFloat64(requestLinesWithheld) - before).To(Equal(float64(sent - finished)))
		// The first notice is written at once, because a killed process writes no later one.
		Expect(told).To(HaveLen(1))
		Expect(told[0]).To(HaveKeyWithValue(LogTenant, ""))
		// By the name the design gives, so a rename does not leave the document behind.
		Expect(testutil.GatherAndCount(metrics.Registry, "gpuaas_gateway_request_lines_withheld_total")).To(Equal(1))
	})

	// Mutations that turn this red: share one budget between tenants; charge a served request to it; leave the first
	// line of a served request out when the budget was empty as it arrived; count one line of the two.
	It("bounds what one tenant's refused requests write, and leaves its served ones and other tenants whole", func() {
		buf := &lineBuffer{}
		s := &Server{}
		s.LogRequests(buf)
		before := testutil.ToFloat64(requestLinesWithheld)
		for range 3 * requestBurst {
			handleOnce(s, testTenant, true)
		}
		finished, accepted, told := byMessage(buf)
		Expect([]int{finished, accepted, len(told)}).To(Equal([]int{3 * requestBurst, 3 * requestBurst, 0}))

		const refused = 10 * requestBurst
		for range refused {
			handleOnce(s, testTenant, false)
		}
		kept, accepted, told := byMessage(buf)
		kept -= finished
		Expect(kept).To(And(BeNumerically(">=", requestBurst), BeNumerically("<", 2*requestBurst)))
		Expect(accepted).To(Equal(finished + kept))
		Expect(testutil.ToFloat64(requestLinesWithheld) - before).To(Equal(float64(2 * (refused - kept))))
		Expect(told).To(HaveLen(1))
		Expect(told[0]).To(HaveKeyWithValue(LogTenant, testTenant))

		handleOnce(s, testTenant, true)
		handleOnce(s, "another-tenant", false)
		after, acceptedAfter, _ := byMessage(buf)
		Expect([]int{after, acceptedAfter}).To(Equal([]int{finished + kept + 2, finished + kept + 2}))
	})

	// Mutation that turns this red: drop what was counted after the first notice.
	It("tells of every withheld line in the end, once per interval", func() {
		buf := &lineBuffer{}
		s := &Server{}
		s.LogRequests(buf)
		s.lineBudget.noticeEvery = 20 * time.Millisecond
		for range 5 {
			s.lineBudget.withhold(testTenant, 2)
		}
		Eventually(func() float64 {
			sum := 0.0
			_, _, told := byMessage(buf)
			for _, l := range told {
				sum += l[LogLeftOut].(float64)
			}
			return sum
		}).Should(Equal(10.0))
		_, _, told := byMessage(buf)
		Expect(told).To(HaveLen(2))
	})

	// Mutations that turn this red: write the end without settling first; keep a notice for later once settled.
	It("tells of every withheld line before the line that ends the log", func() {
		buf := &lineBuffer{}
		s := &Server{}
		end := s.LogRequests(buf)
		s.lineBudget.noticeEvery = 60 * time.Millisecond
		s.lineBudget.withhold(testTenant, 2)
		s.lineBudget.withhold(testTenant, 3)
		s.lineBudget.withhold("another-tenant", 1)
		s.lineBudget.settle()
		// A request that came in while the log was ending: its notice cannot wait, because the end may be the next line.
		s.lineBudget.withhold(testTenant, 4)
		_, _, told := byMessage(buf)
		sum := 0.0
		for _, l := range told {
			sum += l[LogLeftOut].(float64)
		}
		Expect(sum).To(Equal(10.0))
		Expect(end(context.Background())).To(Succeed())
		_, lines := buf.lines()
		Expect(lines[len(lines)-1]).To(HaveKeyWithValue("msg", LogClosed))
		Consistently(func() int { _, now := buf.lines(); return len(now) }, "150ms").Should(Equal(len(lines)))
	})

	// Mutation that turns this red: leave owed unset in LogRequests.
	It("settles the notices when the log ends", func() {
		buf := &lineBuffer{}
		s := &Server{}
		end := s.LogRequests(buf)
		s.lineBudget.withhold(testTenant, 2)
		s.lineBudget.withhold(testTenant, 3)
		Expect(end(context.Background())).To(Succeed())
		_, _, told := byMessage(buf)
		Expect(told).To(HaveLen(2))
		Expect(told[1]).To(HaveKeyWithValue(LogLeftOut, 3.0))
	})
})

var _ = Describe("the numbers of the request lines", func() {
	parse := func(buf *lineBuffer) (out []map[string]any) {
		raw, _ := buf.lines()
		for line := range strings.Lines(raw) {
			m := map[string]any{}
			ExpectWithOffset(1, json.Unmarshal([]byte(line), &m)).To(Succeed(), line)
			out = append(out, m)
		}
		return out
	}

	// Mutations that turn this red: count outside the lock; leave the number off the notice; write no line at the start
	// or at the end; give every process the same writer.
	It("counts every line from one without a break, in the order they are in the file", func() {
		buf, other := &lineBuffer{}, &lineBuffer{}
		s := &Server{}
		before := testutil.ToFloat64(requestLogLines.WithLabelValues())
		end := s.LogRequests(buf)
		var all sync.WaitGroup
		for i := range 50 {
			all.Go(func() {
				for range 20 {
					handleOnce(s, testTenant, i%2 == 0)
				}
			})
		}
		all.Wait()
		// No request is open, so there is nothing to wait for.
		over, cancel := context.WithCancel(context.Background())
		cancel()
		Expect(end(over)).To(Succeed())
		Expect(end(over)).To(Succeed())
		lines := parse(buf)
		for i, l := range lines {
			Expect(l).To(HaveKeyWithValue(LogLineNo, float64(i+1)))
			Expect(l).To(HaveKeyWithValue(LogWriter, lines[0][LogWriter]))
		}
		Expect(lines[0]).To(HaveKeyWithValue("msg", LogOpened))
		Expect(lines[len(lines)-1]).To(HaveKeyWithValue("msg", LogClosed))
		// The counter is the process's own, and the servers of other tests still write a mark now and then.
		Expect(testutil.ToFloat64(requestLogLines.WithLabelValues()) - before).To(And(
			BeNumerically(">=", len(lines)), BeNumerically("<", 2*len(lines))))
		// By the name the alert reads.
		Expect(testutil.GatherAndCount(metrics.Registry, "gpuaas_gateway_request_log_lines_total")).To(Equal(1))

		(&Server{}).LogRequests(other)
		Expect(parse(other)[0][LogWriter]).NotTo(Equal(lines[0][LogWriter]))
	})

	// Mutations that turn this red: write one mark only; go on after the end.
	It("shows that a process with no requests lives, until it says that it ended", func() {
		buf := &lineBuffer{}
		s := &Server{}
		s.LogRequests(buf)
		s.requestLines.mark.Stop()
		s.requestLines.say(LogMark, 5*time.Millisecond)
		Eventually(func() int { return len(parse(buf)) }).Should(BeNumerically(">=", 5))
		Expect(s.requestLines.close(context.Background())).To(Succeed())
		n := len(parse(buf))
		// A mark that was due just then and waited for the lock.
		s.requestLines.say(LogMark, time.Hour)
		Consistently(func() int { return len(parse(buf)) }, "50ms").Should(Equal(n))
		Expect(parse(buf)[n-1]).To(HaveKeyWithValue("msg", LogClosed))
	})

	// A drain that timed out leaves handlers behind, and an end written before their last lines would hide the loss of these.
	//
	// Mutations that turn this red: write the end whatever is open; do not count a request; never count one as over.
	It("says that it ended only when no request can still write", func() {
		buf := &lineBuffer{}
		s := &Server{}
		end := s.LogRequests(buf)
		Expect(s.requestLines.enter()).To(BeTrue())
		rs := &requestSpan{ctx: context.Background(), span: trace.SpanFromContext(context.Background())}
		l := s.startRequestLog(rs, nil, &codeWriter{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}, "req-1")
		l.accepted(testTenant)
		l.forwarded("m", "b")

		cut, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		Expect(end(cut)).To(MatchError(ContainSubstring("1 requests may still write a line")))
		Expect(parse(buf)).NotTo(ContainElement(HaveKeyWithValue("msg", LogClosed)))

		ended := make(chan error, 1)
		late, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		go func() { ended <- end(late) }()
		Consistently(ended, "50ms").ShouldNot(Receive())
		l.finish()
		s.requestLines.leave()
		Eventually(ended, "5s").Should(Receive(BeNil()))
		lines := parse(buf)
		Expect(lines[len(lines)-2]).To(HaveKeyWithValue("msg", LogFinished))
		Expect(lines[len(lines)-1]).To(HaveKeyWithValue("msg", LogClosed))
	})

	// A drain that timed out can leave a handler that has only just begun.
	//
	// Mutations that turn this red: let a request in after the end; count a request only after its first steps; leave countedInLog out of the route.
	It("lets no request begin after it said that it ended", func() {
		buf := &lineBuffer{}
		s := &Server{}
		end := s.LogRequests(buf)
		Expect(end(context.Background())).To(Succeed())
		n := len(parse(buf))
		// This server has nothing else to answer with, so any step after the refusal would panic.
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		Expect(w.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(w.Header()).To(HaveKeyWithValue("Connection", []string{"close"}))
		Expect(parse(buf)).To(HaveLen(n))
	})
})

// handleOnce runs one request's lines: served means that a backend was asked.
func handleOnce(s *Server, tenant string, served bool) {
	rs := &requestSpan{ctx: context.Background(), span: trace.SpanFromContext(context.Background())}
	l := s.startRequestLog(rs, nil, &codeWriter{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}, "req-1")
	if tenant != "" {
		l.accepted(tenant)
	}
	if served {
		l.forwarded("m", "b")
	}
	l.finish()
}

// byMessage counts the finish and the accept lines, and returns the notices of withheld ones.
func byMessage(buf *lineBuffer) (finished, accepted int, told []map[string]any) {
	_, lines := buf.lines()
	for _, l := range lines {
		switch l["msg"] {
		case LogFinished:
			finished++
		case LogAccepted:
			accepted++
		case LogWithheld:
			told = append(told, l)
		}
	}
	return finished, accepted, told
}

var _ = Describe("the request id the usage ledger keeps", func() {
	// Mutations that turn this red: cut a long id; keep an id that has the form of a hash, or one that is not UTF-8.
	It("is the id itself or its hash, so two ids never share one", func() {
		long := strings.Repeat("r", usage.MaxIDBytes)
		for _, id := range []string{"req-1", "two words", long} {
			Expect(LedgerRequestID(id)).To(Equal(id))
		}
		for _, id := range []string{long + "a", long + "b", StoredRequestID(long + "a"), "sha256:x", "a\xff", "a\xfe"} {
			Expect(LedgerRequestID(id)).To(Equal(StoredRequestID(id)), id)
			Expect(StoredRequestID(id)).To(HavePrefix("sha256:"))
		}
		u := &usageTrace{}
		u.identify(long + "a")
		Expect(u.rec.RequestID).To(Equal(StoredRequestID(long + "a")))
	})
})

var _ = Describe("the usage export's read counter", func() {
	It("counts an answered page and not a refused one", func() {
		status := http.StatusOK
		h := countExportReads(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		before := testutil.ToFloat64(usageExportReads.WithLabelValues())
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/usage/records", nil))
		status = http.StatusInternalServerError
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/usage/records", nil))
		Expect(testutil.ToFloat64(usageExportReads.WithLabelValues()) - before).To(Equal(1.0))
	})
})
