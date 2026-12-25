package gateway

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// histSample reads one child's observation count and sum, so a spec can assert on the delta its request added.
func histSample(vec *prometheus.HistogramVec, tenant, model string) (uint64, float64) {
	m := &dto.Metric{}
	o, err := vec.GetMetricWithLabelValues(tenant, model)
	if err != nil {
		return 0, 0
	}
	if err := o.(prometheus.Metric).Write(m); err != nil {
		return 0, 0
	}
	return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
}

// sseStep is one write an upstream stub makes, after waiting its delay.
type sseStep struct {
	wait time.Duration
	data string
}

// sseUpstream answers with the given status and content type and writes each step with a flush after it.
func sseUpstream(code int, contentType string, steps []sseStep) *httptest.Server {
	return sseUpstreamEncoded(code, contentType, "", steps)
}

// sseUpstreamEncoded is sseUpstream with a Content-Encoding header, when encoding is not empty.
func sseUpstreamEncoded(code int, contentType, encoding string, steps []sseStep) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		if encoding != "" {
			w.Header().Set("Content-Encoding", encoding)
		}
		w.WriteHeader(code)
		w.(http.Flusher).Flush()
		for _, s := range steps {
			time.Sleep(s.wait)
			_, _ = w.Write([]byte(s.data))
			w.(http.Flusher).Flush()
		}
	}))
}

// flushesThenFails lets its first ok flushes through and fails every one after, as a client that leaves mid-stream does.
type flushesThenFails struct {
	http.ResponseWriter
	ok int
}

func (f *flushesThenFails) FlushError() error {
	if f.ok > 0 {
		f.ok--
		return http.NewResponseController(f.ResponseWriter).Flush()
	}
	return errors.New("connection closed")
}

// noFlushWriter hides every flush method of the writer it wraps, as a writer that cannot stream does.
type noFlushWriter struct{ w http.ResponseWriter }

func (n noFlushWriter) Header() http.Header         { return n.w.Header() }
func (n noFlushWriter) Write(b []byte) (int, error) { return n.w.Write(b) }
func (n noFlushWriter) WriteHeader(c int)           { n.w.WriteHeader(c) }

// scanAll feeds the scanner the stream cut at the given offsets and returns how many content events it completed.
func scanAll(stream string, cuts ...int) int {
	var s contentScanner
	n, prev := 0, 0
	for _, c := range append(cuts, len(stream)) {
		n += s.scan([]byte(stream[prev:c]))
		prev = c
	}
	return n
}

var _ = Describe("contentScanner", func() {
	DescribeTable("counts only events with a non-empty content or text value",
		func(stream string, want int) {
			Expect(scanAll(stream)).To(Equal(want))
			// Every single cut point, so a key, a colon, an escape or a CRLF split across reads is covered.
			for i := 1; i < len(stream); i++ {
				Expect(scanAll(stream, i)).To(Equal(want), "cut at %d", i)
			}
			// And one byte per read, the worst split an upstream can produce.
			cuts := make([]int, 0, len(stream))
			for i := 1; i < len(stream); i++ {
				cuts = append(cuts, i)
			}
			Expect(scanAll(stream, cuts...)).To(Equal(want))
		},
		Entry("role-only first chunk", "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n", 0),
		Entry("chat content", "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n", 1),
		Entry("spaced JSON", "data: {\"choices\": [{\"delta\": {\"content\" : \"Hi\"}}]}\n\n", 1),
		Entry("completions text", "data: {\"choices\":[{\"text\":\"Hi\",\"index\":0}]}\n\n", 1),
		Entry("empty text", "data: {\"choices\":[{\"text\":\"\"}]}\n\n", 0),
		Entry("escaped first character", "data: {\"choices\":[{\"delta\":{\"content\":\"\\\"\"}}]}\n\n", 1),
		Entry("null content", "data: {\"choices\":[{\"delta\":{\"content\":null,\"tool_calls\":[{\"index\":0}]}}]}\n\n", 0),
		Entry("reasoning content only", "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"hm\"}}]}\n\n", 0),
		Entry("a key name quoted inside another value", "data: {\"choices\":[{\"delta\":{\"content\":\"\",\"x\":\"\\\"content\\\":\\\"y\"}}]}\n\n", 0),
		Entry("text as a value, not a key", "data: {\"type\":\"text\"}\n\n", 0),
		Entry("logprobs content is an array", "data: {\"choices\":[{\"delta\":{\"content\":\"\"},\"logprobs\":{\"content\":[]}}]}\n\n", 0),
		Entry("usage chunk and DONE", "data: {\"choices\":[],\"usage\":{\"completion_tokens\":3}}\n\ndata: [DONE]\n\n", 0),
		Entry("CRLF events", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\r\n\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\r\n\r\n", 2),
		Entry("CR-only events", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\r\rdata: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\r\r", 2),
		Entry("a key and its value on consecutive data lines", "data: {\"choices\":[{\"delta\":{\"content\"\ndata: : \"Hi\"}}]}\n\n", 1),
		Entry("a key and its value split by a blank line", "data: {\"content\"\n\ndata: : \"Hi\"}\n\n", 0),
		Entry("an event never ended", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n", 0),
		Entry("content in a comment line", ": {\"choices\":[{\"delta\":{\"content\":\"ping\"}}]}\n\n", 0),
		Entry("content in a field other than data", "id: {\"content\":\"x\"}\ndatum: {\"content\":\"x\"}\n\n", 0),
		Entry("a data field with no space after its colon", "data:{\"choices\":[{\"text\":\"a\"}]}\n\n", 1),
		Entry("a comment and an event field", ": ping\n\nevent: message\ndata: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n", 1),
	)

	DescribeTable("reads an engine's failure and the end of the answer as a client would",
		func(stream string, errored, ended bool) {
			check := func(at string, cuts ...int) {
				var s contentScanner
				prev := 0
				for _, c := range append(cuts, len(stream)) {
					s.scan([]byte(stream[prev:c]))
					prev = c
				}
				Expect([]bool{s.errored, s.ended}).To(Equal([]bool{errored, ended}), at)
			}
			check("whole")
			for i := 1; i < len(stream); i++ {
				check("cut", i)
			}
		},
		Entry("an error event", "data: {\"error\": {\"message\": \"x\"}}\n\n", true, false),
		Entry("an error after other keys", "data: {\"id\":\"a\",\"choices\":[{\"index\":0}],\"error\":{}}\n\n", true, false),
		Entry("a null error", "data: {\"error\": null}\n\n", false, false),
		Entry("an error object inside the answer's metadata", "data: {\"choices\":[{\"tool\":{\"error\":{\"code\":1}}}]}\n\ndata: [DONE]\n\n", false, true),
		Entry("an error object inside metadata, then a real one", "data: {\"meta\":{\"error\":{}}}\n\ndata: {\"error\":{}}\n\n", true, false),
		Entry("braces inside a string", "data: {\"a\":\"}{\",\"error\":{}}\n\n", true, false),
		Entry("an event cut off mid-object, then an error", "data: {\"a\":{\n\ndata: {\"error\":{}}\n\n", true, false),
		Entry("an error behind a byte order mark", "\xef\xbb\xbfdata: {\"error\":{}}\n\ndata: [DONE]\n\n", true, true),
		Entry("half a byte order mark is part of the first line", "\xef\xbbdata: {\"error\":{}}\n\ndata: [DONE]\n\n", false, true),
		Entry("a byte order mark later in the stream", "data: x\n\n\xef\xbb\xbfdata: {\"error\":{}}\n\n", false, false),
		Entry("the end", "data: [DONE]\n\n", false, true),
		Entry("the end, then an error", "data: [DONE]\n\ndata: {\"error\":{}}\n\n", false, true),
		Entry("[DONE] as one line of a longer event, then an error", "data: [DONE]\ndata: x\n\ndata: {\"error\":{}}\n\n", true, false),
		Entry("[DONE] as a later line of an event, then an error", "data: x\ndata: [DONE]\n\ndata: {\"error\":{}}\n\n", true, false),
		Entry("[DONE] beside an empty data line", "data\ndata: [DONE]\n\n", false, false),
		Entry("[DONE] with a comment and an id", ": ping\nid: 1\ndata: [DONE]\n\n", false, true),
	)

	It("does not allocate per chunk", func() {
		var s contentScanner
		chunk := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")
		Expect(testing.AllocsPerRun(100, func() { s.scan(chunk) })).To(BeZero())
	})
})

var _ = Describe("time_to_first_content_seconds and inter_chunk_gap_seconds", func() {
	It("time the first content event, not the role chunk, and the gaps between content events", func() {
		up := sseUpstream(http.StatusOK, "text/event-stream", []sseStep{
			{0, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n"},
			// The first content event arrives in three reads: split inside its key, then held open before its blank line.
			{100 * time.Millisecond, "data: {\"choices\":[{\"delta\":{\"con"},
			{50 * time.Millisecond, "tent\":\"Hi\"}}]}\n"},
			{100 * time.Millisecond, "\n"},
			{100 * time.Millisecond, "data: {\"choices\":[{\"delta\":{\"content\":\" there\"}}]}\r\n\r\n"},
			{100 * time.Millisecond, "data: {\"choices\":[{\"delta\":{\"content\":\"!\"},\"finish_reason\":\"stop\"}]}\n\n"},
			{0, "data: {\"choices\":[],\"usage\":{\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"},
		})
		defer up.Close()
		s := newProxyServer(up.URL, 600)

		byteN, byteSum := histSample(timeToFirstByte, testTenant, testModel)
		firstN, firstSum := histSample(timeToFirstContent, testTenant, testModel)
		gapN, gapSum := histSample(interChunkGap, testTenant, testModel)

		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true}`))
		Expect(rr.Code).To(Equal(http.StatusOK))

		n, sum := histSample(timeToFirstByte, testTenant, testModel)
		Expect(n - byteN).To(BeEquivalentTo(1))
		firstByte := sum - byteSum
		n, sum = histSample(timeToFirstContent, testTenant, testModel)
		Expect(n - firstN).To(BeEquivalentTo(1))
		firstContent := sum - firstSum
		// 100ms + 50ms + 100ms of upstream delay precede the blank line that completes the first content event.
		Expect(firstContent).To(BeNumerically(">=", 0.25))
		Expect(firstContent).To(BeNumerically("<", 1.0))
		// The header flush is the first byte, so it comes well before the first content.
		Expect(firstByte).To(BeNumerically("<", firstContent-0.2))

		n, sum = histSample(interChunkGap, testTenant, testModel)
		// Three content events give two gaps of about 100ms each.
		Expect(n - gapN).To(BeEquivalentTo(2))
		Expect(sum - gapSum).To(BeNumerically("~", 0.2, 0.1))

		// The documented names are what a dashboard queries, so the scrape must carry them verbatim.
		scrape := httptest.NewRecorder()
		s.MetricsHandler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		Expect(scrape.Body.String()).To(ContainSubstring("gpuaas_gateway_time_to_first_content_seconds_bucket"))
		Expect(scrape.Body.String()).To(ContainSubstring("gpuaas_gateway_inter_chunk_gap_seconds_bucket"))
	})

	It("observes a zero gap for content events one read delivered together", func() {
		up := sseUpstream(http.StatusOK, "text/event-stream; charset=utf-8", []sseStep{
			{0, "data: {\"choices\":[{\"text\":\"a\"}]}\n\ndata: {\"choices\":[{\"text\":\"b\"}]}\n\ndata: {\"choices\":[{\"text\":\"c\"}]}\n\n"},
		})
		defer up.Close()
		s := newProxyServer(up.URL, 600)
		firstN, _ := histSample(timeToFirstContent, testTenant, testModel)
		gapN, gapSum := histSample(interChunkGap, testTenant, testModel)

		s.Handler().ServeHTTP(httptest.NewRecorder(), authedRequest(`{"model":"`+testModel+`","stream":true}`))

		n, _ := histSample(timeToFirstContent, testTenant, testModel)
		Expect(n - firstN).To(BeEquivalentTo(1))
		n, sum := histSample(interChunkGap, testTenant, testModel)
		Expect(n - gapN).To(BeEquivalentTo(2))
		Expect(sum - gapSum).To(BeNumerically("<", 0.01))
	})

	DescribeTable("observe nothing for a response that is not a successful event stream",
		func(code int, contentType, encoding string) {
			// The body is plain text even when a Content-Encoding is declared, so only the header can keep it out.
			up := sseUpstreamEncoded(code, contentType, encoding, []sseStep{
				{0, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n"},
				{0, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n"},
			})
			defer up.Close()
			s := newProxyServer(up.URL, 600)
			firstN, _ := histSample(timeToFirstContent, testTenant, testModel)
			gapN, _ := histSample(interChunkGap, testTenant, testModel)

			req := authedRequest(`{"model":"` + testModel + `"}`)
			if encoding != "" {
				// The client asking for it is what makes Go's transport pass the encoded body through instead of decoding it itself.
				req.Header.Set("Accept-Encoding", encoding)
			}
			s.Handler().ServeHTTP(httptest.NewRecorder(), req)

			n, _ := histSample(timeToFirstContent, testTenant, testModel)
			Expect(n).To(Equal(firstN))
			n, _ = histSample(interChunkGap, testTenant, testModel)
			Expect(n).To(Equal(gapN))
		},
		Entry("a non-streaming JSON completion", http.StatusOK, "application/json", ""),
		Entry("an upstream error sent as an event stream", http.StatusInternalServerError, "text/event-stream", ""),
		Entry("a content-encoded event stream", http.StatusOK, "text/event-stream", "gzip"),
	)

	// Mutation that turns this red: keep pending content after a failed flush, so the handler's return settles it as delivered.
	It("observes nothing when the header flush succeeded and the content flush failed", func() {
		up := sseUpstream(http.StatusOK, "text/event-stream", []sseStep{
			{20 * time.Millisecond, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"},
		})
		defer up.Close()
		s := newProxyServer(up.URL, 600)
		firstN, _ := histSample(timeToFirstContent, testTenant, testModel)

		s.Handler().ServeHTTP(&flushesThenFails{ResponseWriter: httptest.NewRecorder(), ok: 1}, authedRequest(`{"model":"`+testModel+`","stream":true}`))

		n, _ := histSample(timeToFirstContent, testTenant, testModel)
		Expect(n).To(Equal(firstN))
	})

	It("observes nothing when every flush to the client fails", func() {
		up := sseUpstream(http.StatusOK, "text/event-stream", []sseStep{
			{0, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"},
			{0, "data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\n"},
		})
		defer up.Close()
		firstN, _ := histSample(timeToFirstContent, testTenant, testModel)
		gapN, _ := histSample(interChunkGap, testTenant, testModel)

		rec := &statusRecorder{ResponseWriter: failingFlusher{httptest.NewRecorder()}, code: http.StatusOK,
			stream: newStreamTiming(time.Now(), testTenant, testModel)}
		u, err := url.Parse(up.URL)
		Expect(err).NotTo(HaveOccurred())
		newReverseProxy(u, http.DefaultTransport, func(int, error) {}).ServeHTTP(rec,
			httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}")))

		n, _ := histSample(timeToFirstContent, testTenant, testModel)
		Expect(n).To(Equal(firstN))
		n, _ = histSample(interChunkGap, testTenant, testModel)
		Expect(n).To(Equal(gapN))
	})
})
