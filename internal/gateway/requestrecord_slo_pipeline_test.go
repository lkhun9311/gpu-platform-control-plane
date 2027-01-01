package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/sloledger"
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

	// The replay rebuilds the counters from the record, so it must hold the series this process exported and no other.
	// A series the gateway creates only as it counts has no zero sample, and one the replay invents would give its first increment to a rate.
	It("is replayed into the series the gateway itself exported", func() {
		exported := func() map[string]bool {
			out := map[string]bool{}
			families, err := metrics.Registry.Gather()
			Expect(err).NotTo(HaveOccurred())
			for _, f := range families {
				name := f.GetName()
				if name != metricPrefix+"stream_outcomes_total" && name != metricPrefix+"time_to_first_content_seconds" {
					continue
				}
				for _, m := range f.GetMetric() {
					labels := map[string]string{}
					for _, l := range m.GetLabel() {
						labels[l.GetName()] = l.GetValue()
					}
					// The first content histogram has no tenant, so another spec's requests for this model are in it too.
					if tenant, has := labels["tenant"]; !has || tenant == testTenant {
						out[name+"|"+tenant+"|"+labels["model"]+"|"+labels["outcome"]] = true
					}
				}
			}
			return out
		}
		before := exported()
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame + "data: [DONE]\n\n"))
		}))
		DeferCleanup(up.Close)
		path := filepath.Join(GinkgoT().TempDir(), "record.jsonl")
		rec, err := OpenRequestRecorder(path)
		Expect(err).NotTo(HaveOccurred())
		// The second gateway looks its backend up, so a model no deployment serves is refused before routing, under the unresolved label.
		// Both write one record, as two requests of one process would.
		for _, upstream := range []string{up.URL, ""} {
			s := newAdmissionServer(upstream, tierStandard, AdmissionOff, nil)
			s.recorder = rec
			gw := httptest.NewServer(s.Handler())
			DeferCleanup(gw.Close)
			model := testModel
			if upstream == "" {
				model = "no-such-model"
			}
			body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
			req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+testKey)
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		DeferCleanup(func() { _ = rec.Close() })
		Eventually(func() int { return len(readRecord(path)) }).Should(Equal(4))

		f, err := os.Open(path)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = f.Close() }()
		records := &sloledger.GatewayRecords{}
		Expect(records.Add(path, f)).To(Succeed())
		series, err := sloledger.BuildSeries([]sloledger.Process{{Pod: "g0", Records: records}}, sloledger.ReplayConfig{Namespace: "gw", Step: time.Minute})
		Expect(err).NotTo(HaveOccurred())
		replayed := map[string]bool{}
		for _, s := range series {
			name := strings.TrimSuffix(strings.TrimSuffix(s.Name, "_count"), "_bucket")
			replayed[name+"|"+s.Labels["tenant"]+"|"+s.Labels["model"]+"|"+s.Labels["outcome"]] = true
		}
		after := exported()
		Expect(replayed).To(HaveKey(ContainSubstring("|"+unresolvedModelLabel+"|")), "the unresolved request is in no replayed series")
		for key := range replayed {
			Expect(after).To(HaveKey(key), "the replay holds a series the gateway never exported")
		}
		// Other specs of this process export series too, so only what these two requests added must be in the replay.
		for key := range after {
			if !before[key] {
				Expect(replayed).To(HaveKey(key), "the gateway exported a series the replay does not hold")
			}
		}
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
