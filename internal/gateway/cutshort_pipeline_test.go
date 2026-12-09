package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Every spec here runs the handler behind a real httptest.Server, because ReverseProxy suppresses its abort panic when
// there is no server in the request's context, and the earlier tests that drove the handler directly never saw a
// stream cut short at all (issue #571).
var _ = Describe("a response cut short", func() {
	const frame = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"
	body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`

	// serve puts the gateway with a request record in front of upstream and returns its URL and the record's path.
	serve := func(upstream http.HandlerFunc, configure func(*Server)) (string, string) {
		up := httptest.NewServer(upstream)
		DeferCleanup(up.Close)
		path := filepath.Join(GinkgoT().TempDir(), "record.jsonl")
		rec, err := OpenRequestRecorder(path)
		Expect(err).NotTo(HaveOccurred())
		s := newAdmissionServer(up.URL, tierStandard, AdmissionOff, nil)
		s.recorder = rec
		if configure != nil {
			configure(s)
		}
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(func() { gw.Close(); _ = rec.Close() })
		return gw.URL, path
	}
	send := func(ctx context.Context, url string) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		return http.DefaultClient.Do(req)
	}
	// doneLine waits for the request's done line, which is written as the handler unwinds.
	doneLine := func(path string) map[string]any {
		var done map[string]any
		Eventually(func() bool {
			for _, l := range readRecord(path) {
				if l["ev"] == "done" {
					done = l
					return true
				}
			}
			return false
		}).Should(BeTrue(), "no done line was written")
		return done
	}
	cut := func(cause string) float64 {
		return testutil.ToFloat64(responsesCutShort.WithLabelValues(testTenant, testModel, cause))
	}
	ok := func() float64 { return testutil.ToFloat64(requests.WithLabelValues(testTenant, testModel, "200")) }

	// The control: a stream that ends by itself is recorded as before, with no cause and nothing counted as cut.
	It("leaves a complete stream as it was", func() {
		url, path := serve(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame + "data: [DONE]\n\n"))
		}, nil)
		before := cut(cutShortUpstream)
		resp, err := send(context.Background(), url)
		Expect(err).NotTo(HaveOccurred())
		_, readErr := io.ReadAll(resp.Body)
		Expect(readErr).NotTo(HaveOccurred(), "a complete stream must read to its end")
		Expect(doneLine(path)).NotTo(HaveKey("cutShort"))
		Expect(cut(cutShortUpstream)).To(Equal(before))
	})

	// Mutations that turn this red: let the abort panic unwind uncaught, or swallow it without raising it again.
	It("records and counts an upstream that dies mid-stream, and still aborts the client", func() {
		url, path := serve(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}, nil)
		cutBefore, okBefore := cut(cutShortUpstream), ok()
		resp, err := send(context.Background(), url)
		Expect(err).NotTo(HaveOccurred())
		_, readErr := io.ReadAll(resp.Body)
		Expect(readErr).To(MatchError(io.ErrUnexpectedEOF), "the client must see the stream break, not a clean end")
		done := doneLine(path)
		Expect(done["cutShort"]).To(Equal(cutShortUpstream))
		Expect(done["status"]).To(BeNumerically("==", 200))
		Expect(cut(cutShortUpstream) - cutBefore).To(BeNumerically("==", 1))
		Expect(ok()-okBefore).To(BeNumerically("==", 1), "the request must be in requests_total under the status it had")
	})

	// Mutation that turns this red: classify every cut as the upstream's.
	It("names a client that leaves mid-stream", func() {
		url, path := serve(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame))
			w.(http.Flusher).Flush()
			for r.Context().Err() == nil {
				_, _ = w.Write([]byte(frame))
				w.(http.Flusher).Flush()
				time.Sleep(20 * time.Millisecond)
			}
		}, nil)
		ctx, cancel := context.WithCancel(context.Background())
		resp, err := send(ctx, url)
		Expect(err).NotTo(HaveOccurred())
		buf := make([]byte, len(frame))
		_, err = io.ReadFull(resp.Body, buf)
		Expect(err).NotTo(HaveOccurred())
		cancel()
		_ = resp.Body.Close()
		Expect(doneLine(path)["cutShort"]).To(Equal(cutShortClient))
	})

	// errorEvent is the event the gateway closes a cut stream with.
	errorEvent := func(cause string) string {
		return `data: {"error":{"code":"` + cause + `","message":"` + cutShortMessages[cause] + `"}}` + "\n\n"
	}
	// cutAfter is an upstream that sends sent with the given headers and then dies.
	cutAfter := func(sent string, headers map[string][]string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for k, vs := range headers {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(sent))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
	}
	// rawBody reads the whole response, asking for gzip so the client does not decode a compressed one.
	rawBody := func(url string) (string, error) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		got, readErr := io.ReadAll(resp.Body)
		return string(got), readErr
	}

	// Each entry is what the upstream sent before it died, and the exact bytes the client must then hold.
	// The connection is aborted in every case; only whether the error event is added differs.
	DescribeTable("closing a stream its upstream cut",
		func(sent string, headers map[string][]string, want string) {
			url, path := serve(cutAfter(sent, headers), nil)
			got, readErr := rawBody(url)
			Expect(readErr).To(HaveOccurred(), "the connection must still be aborted")
			Expect(got).To(Equal(want))
			Expect(doneLine(path)["cutShort"]).To(Equal(cutShortUpstream))
		},
		// Mutation that turns these red: drop the call that writes the event.
		Entry("cut between events: one error event, no [DONE]", frame, nil, frame+errorEvent(cutShortUpstream)),
		Entry("cut after the headers, before any event: the error event alone", "", nil, errorEvent(cutShortUpstream)),
		// Mutation that turns this red: drop the boundary check.
		Entry("cut in the middle of an event: nothing added that would complete it", frame+`data: {"choices":[{"delta":{"con`, nil,
			frame+`data: {"choices":[{"delta":{"con`),
		Entry("cut inside [DONE] before its blank line: [DONE] is not completed", frame+"data: [DONE]\n", nil, frame+"data: [DONE]\n"),
		// Mutation that turns this red: drop the [DONE] check.
		Entry("cut after a complete [DONE]: the answer had ended, so no error", frame+"data: [DONE]\n\n", nil, frame+"data: [DONE]\n\n"),
		// Mutation that turns these red: end lines only at LF.
		Entry("cut between events framed with CRLF: one error event", "data: {}\r\n\r\n", nil, "data: {}\r\n\r\n"+errorEvent(cutShortUpstream)),
		Entry("cut after a complete [DONE] framed with CRLF: no error", "data: [DONE]\r\n\r\n", nil, "data: [DONE]\r\n\r\n"),
		Entry("cut between events framed with CR: one error event", "data: {}\r\r", nil, "data: {}\r\r"+errorEvent(cutShortUpstream)),
		// Mutation that turns this red: require the space after the colon.
		Entry("cut after [DONE] written without the optional space: no error", "data:[DONE]\n\n", nil, "data:[DONE]\n\n"),
		// Mutation that turns this red: match [DONE] anywhere in the bytes.
		Entry("a comment quoting [DONE] does not end the stream: one error event", ": data: [DONE]\n\n", nil, ": data: [DONE]\n\n"+errorEvent(cutShortUpstream)),
		// Mutation that turns this red: treat any event with a [DONE] data line as the end.
		Entry("an event whose data is more than [DONE] does not end the stream", "data: x\ndata: [DONE]\n\n", nil, "data: x\ndata: [DONE]\n\n"+errorEvent(cutShortUpstream)),
		// Mutation that turns these red: count a leading byte order mark as part of the first line.
		Entry("cut after [DONE] behind a byte order mark: no error", "\xef\xbb\xbfdata: [DONE]\n\n", nil, "\xef\xbb\xbfdata: [DONE]\n\n"),
		Entry("cut right after a byte order mark: one error event", "\xef\xbb\xbf", nil, "\xef\xbb\xbf"+errorEvent(cutShortUpstream)),
		// Mutation that turns these red: treat a partly sent byte order mark as a boundary.
		Entry("cut after the first byte of a byte order mark: nothing added", "\xef", nil, "\xef"),
		Entry("cut after two bytes of a byte order mark: nothing added", "\xef\xbb", nil, "\xef\xbb"),
		// Mutation that turns this red: split Cache-Control on every comma.
		Entry("no-transform quoted inside another directive's argument: one error event", "data: {}\n\n",
			map[string][]string{"Cache-Control": {`private="X-A, no-transform, X-B"`}}, "data: {}\n\n"+errorEvent(cutShortUpstream)),
		// Mutation that turns this red: read each Cache-Control line on its own.
		// HTTP joins repeated lines with a comma, so a quoted argument can open on one line and close on the next.
		Entry("no-transform after a quoted argument split across two lines: nothing added", "data: {}\n\n",
			map[string][]string{"Cache-Control": {`private="X-A`, `X-B", no-transform`}}, "data: {}\n\n"),
		// Mutation that turns this red: ignore Cache-Control.
		Entry("an upstream that forbids transformation: nothing added", "data: {}\n\n",
			map[string][]string{"Cache-Control": {"no-cache", "No-Transform"}}, "data: {}\n\n"),
		// Mutation that turns this red: read only the first Content-Encoding value.
		// The bytes end in a blank line, so only the encoding check, not the event boundary, keeps the event out.
		Entry("a compressed stream, even behind an identity value: nothing added", "\x1f\x8b\x08\x00\n\n",
			map[string][]string{"Content-Encoding": {"identity", "gzip"}}, "\x1f\x8b\x08\x00\n\n"),
	)

	// Mutation that turns this red: write the event whatever the content type.
	It("appends nothing to a response that is not an event stream", func() {
		// It ends in a blank line, so only the content type, not the event boundary, keeps the event out.
		const partial = "{\"choices\":[\n\n"
		url, _ := serve(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(partial))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}, nil)
		got, readErr := rawBody(url)
		Expect(readErr).To(HaveOccurred())
		Expect(got).To(Equal(partial))
	})

	// Mutation that turns this red: drop the Content-Length check.
	// The event would fill the declared length exactly, and the client would then read a clean end.
	It("appends nothing to an event stream with a Content-Length", func() {
		event := errorEvent(cutShortUpstream)
		url, _ := serve(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(frame)+len(event)))
			_, _ = w.Write([]byte(frame))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}, nil)
		got, readErr := rawBody(url)
		Expect(readErr).To(HaveOccurred(), "the cut must not read as a clean end")
		Expect(got).To(Equal(frame))
	})

	// Mutation that turns this red: never set the idle flag when the bound fires.
	// The order of the idle and client checks is not what this pins: the idle bound cancels only the attempt, so here the
	// client's context is still live and either order names the idle bound.
	It("names the gateway's own idle bound when it is what ended the stream", func() {
		url, path := serve(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}, func(s *Server) { s.bodyIdleTimeout = 200 * time.Millisecond })
		resp, err := send(context.Background(), url)
		Expect(err).NotTo(HaveOccurred())
		got, readErr := io.ReadAll(resp.Body)
		Expect(readErr).To(HaveOccurred(), "an idle cut must not read as a clean end")
		Expect(string(got)).To(Equal(frame + errorEvent(cutShortIdle)))
		Expect(doneLine(path)["cutShort"]).To(Equal(cutShortIdle))
	})
})
