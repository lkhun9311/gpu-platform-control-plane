package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The offline calculator of internal/sloledger reads these fields and nothing else says them:
// a status and a cut cause cannot tell a complete stream from one that ended cleanly without [DONE].
var _ = Describe("the request record's stream fields", func() {
	const frame = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"
	const pause = 80 * time.Millisecond

	serve := func(upstream http.HandlerFunc) (string, string) {
		up := httptest.NewServer(upstream)
		DeferCleanup(up.Close)
		path := filepath.Join(GinkgoT().TempDir(), "record.jsonl")
		rec, err := OpenRequestRecorder(path)
		Expect(err).NotTo(HaveOccurred())
		s := newAdmissionServer(up.URL, tierStandard, AdmissionOff, nil)
		s.recorder = rec
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(func() { gw.Close(); _ = rec.Close() })
		return gw.URL, path
	}
	send := func(url string, stream bool) {
		body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}]}`
		if stream {
			body = `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
		}
		req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	lines := func(path string) (arrive, done map[string]any) {
		Eventually(func() bool {
			for _, l := range readRecord(path) {
				switch l["ev"] {
				case "arrive":
					arrive = l
				case "done":
					done = l
				}
			}
			return done != nil
		}).Should(BeTrue(), "no done line was written")
		return arrive, done
	}

	// Mutation that turns this red: drop tr.streamed from the handler, the maxGap update from streamTiming.flushed, or read the handler's end as the stream's.
	It("names the outcome, the model, the longest gap and the last content of a complete stream", func() {
		url, path := serve(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame))
			w.(http.Flusher).Flush()
			time.Sleep(pause)
			_, _ = w.Write([]byte(frame))
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			w.(http.Flusher).Flush()
			// An engine that keeps the connection open after [DONE] makes nobody wait for content.
			time.Sleep(2 * pause)
		})
		send(url, true)
		arrive, done := lines(path)
		Expect(arrive).To(HaveKeyWithValue("stream", true))
		Expect(done).To(HaveKeyWithValue("streamOutcome", streamComplete))
		Expect(done).To(HaveKeyWithValue("model", testModel))
		Expect(done["maxContentGapNanos"]).To(BeNumerically(">=", float64(pause/2)))
		Expect(done["maxContentGapNanos"]).To(BeNumerically("<", float64(10*time.Second)))
		Expect(done["lastContentUnixNanos"]).To(BeNumerically(">=", done["firstContentUnixNanos"].(float64)+float64(pause/2)))
		Expect(done["streamEndedUnixNanos"]).To(BeNumerically(">=", done["lastContentUnixNanos"]))
		Expect(done["streamEndedUnixNanos"]).To(BeNumerically("<=", done["endedUnixNanos"].(float64)-float64(pause)))
		// The wait the histogram observed starts at the handler's entry, which is before the record's own first stamp.
		Expect(done["firstContentWaitNanos"]).To(BeNumerically(">", done["firstContentUnixNanos"].(float64)-done["enteredUnixNanos"].(float64)))
		Expect(done["firstContentWaitNanos"]).To(BeNumerically("<", float64(10*time.Second)))
	})

	// The case a status cannot show: a 200 whose body ended without [DONE].
	It("names a stream that ended without its last event as cut, under its 200", func() {
		url, path := serve(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame))
		})
		send(url, true)
		_, done := lines(path)
		Expect(done).To(HaveKeyWithValue("status", float64(http.StatusOK)))
		Expect(done).To(HaveKeyWithValue("streamOutcome", streamCutAfterContent))
		Expect(done).NotTo(HaveKey("maxContentGapNanos"))
	})

	// A request that asked for no stream is in no objective, and its lines say so instead of leaving it to a default.
	It("says of a request that asked for no stream that it has no outcome", func() {
		url, path := serve(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"x"}}]}`))
		})
		send(url, false)
		arrive, done := lines(path)
		Expect(arrive).To(HaveKeyWithValue("stream", false))
		// Said, and not left out: a line without the field is then known to come from a gateway that could not say.
		Expect(done).To(HaveKeyWithValue("streamOutcome", "none"))
	})
})
