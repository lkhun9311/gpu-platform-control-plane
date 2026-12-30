package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// vllmWireDir holds what vLLM v0.27.1's CPU build sent, recorded by hack/vllm-wire/capture.sh.
const vllmWireDir = "testdata/vllm-wire/0.27.1-cpu"

// wireCreated is the one part of a chunk that two recordings of the same request differ in: the second it was made.
var wireCreated = regexp.MustCompile(`"created":\d+`)

var _ = Describe("the recorded exchanges of vLLM's running counts", func() {
	wire := func(name string) wireExchange {
		GinkgoHelper()
		e, err := loadWire(vllmWireDir, name)
		Expect(err).NotTo(HaveOccurred())
		return e
	}
	events := func(name string) []string {
		GinkgoHelper()
		body, _ := wire(name).body()
		return wireEvents(body)
	}
	// cutAfter is a recorded exchange as it would have been had the server gone after n events.
	// The events are the recording's own and only the cut is the test's.
	cutAfter := func(name string, n int) wireExchange {
		GinkgoHelper()
		e := wire(name)
		head, _, _ := strings.Cut(e.raw(), "\r\n\r\n")
		body := head + "\r\n\r\n"
		for _, ev := range events(name)[:n] {
			body += fmt.Sprintf("%x\r\n%s\r\n", len(ev), ev)
		}
		e.Response = append(e.Response[:0:0], e.Response[0])
		e.Response[0].Bytes = body
		e.End = "closed"
		return e
	}
	// counts reads the last token count of an event, and ok false when it has none.
	counts := func(ev string) (in, out int64, ok bool) {
		var c struct {
			Usage *struct {
				Prompt     int64 `json:"prompt_tokens"`
				Completion int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSpace(ev), "data: ")), &c) != nil || c.Usage == nil {
			return 0, 0, false
		}
		return c.Usage.Prompt, c.Usage.Completion, true
	}

	var store *usage.Store
	// serve puts a gateway that keeps a usage ledger in front of the given backends, tried in order.
	serve := func(refs ...*BackendRef) string {
		var err error
		store, err = usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
		Expect(err).NotTo(HaveOccurred())
		rec := usage.NewRecorder(store, 64, nil, nil)
		s := newAdmissionServer("", tierStandard, AdmissionOff, nil)
		s.refsOverride = func(string) []*BackendRef { return refs }
		s.RecordUsage(&UsageLedger{Store: store, Recorder: rec})
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(func() { gw.Close(); rec.Close(); _ = store.Close() })
		return gw.URL
	}
	engine := func(raw, name string, counting bool) *BackendRef {
		u, err := url.Parse(raw)
		Expect(err).NotTo(HaveOccurred())
		return &BackendRef{Namespace: testTenantNS, Name: name, URL: u, Model: testModel, CountsWhileRunning: counting}
	}
	// ask sends a stream through the gateway and returns what the caller read.
	ask := func(gw, extra string) string {
		body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true` + extra + `}`
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		return string(got)
	}
	// row waits for the one record of the request.
	row := func() usage.HourlyRow {
		GinkgoHelper()
		var rows []usage.HourlyRow
		Eventually(func() []usage.HourlyRow {
			var err error
			rows, err = store.Hourly(context.Background(), time.Unix(0, 0), time.Now().Add(time.Hour))
			Expect(err).NotTo(HaveOccurred())
			return rows
		}).Should(HaveLen(1))
		Expect(rows[0].Requests).To(BeNumerically("==", 1))
		return rows[0]
	}
	accuracy := func(r usage.HourlyRow) string {
		switch int64(1) {
		case r.EngineFinal:
			return usage.AccuracyEngineFinal
		case r.EnginePartial:
			return usage.AccuracyEnginePartial
		case r.Estimated:
			return usage.AccuracyEstimated
		}
		return usage.AccuracyUnknown
	}
	streamOptions := func(body []byte) (include, running bool, raw string) {
		var req struct {
			StreamOptions json.RawMessage `json:"stream_options"`
		}
		Expect(json.Unmarshal(body, &req)).To(Succeed())
		var o struct {
			Include bool `json:"include_usage"`
			Running bool `json:"continuous_usage_stats"`
		}
		_ = json.Unmarshal(req.StreamOptions, &o)
		return o.Include, o.Running, string(req.StreamOptions)
	}
	// answering gives each request the exchange vLLM gave to the same stream options.
	answering := func(running, final wireExchange) func([]byte) wireExchange {
		none := wire("stream-no-usage")
		return func(body []byte) wireExchange {
			defer GinkgoRecover()
			switch include, run, _ := streamOptions(body); {
			case include && run:
				return running
			case include:
				return final
			}
			return none
		}
	}
	const askFinal = `,"stream_options":{"include_usage":true}`
	const askBoth = `,"stream_options":{"include_usage":true,"continuous_usage_stats":true}`

	It("holds only the files its checksums name, each as it was captured", func() {
		entries, err := os.ReadDir(vllmWireDir)
		Expect(err).NotTo(HaveOccurred())
		n := 0
		for _, f := range entries {
			if name, ok := strings.CutSuffix(f.Name(), ".json"); ok {
				wire(name)
				n++
			}
		}
		Expect(n).To(Equal(6))
		identity, err := os.ReadFile(filepath.Join(vllmWireDir, "identity.txt"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(identity)).To(ContainSubstring(`{"version":"0.27.1`))
	})

	// What the feature rests on: asked for running counts, vLLM puts one on every chunk that has a choice, and nothing
	// else about the chunks changes.
	It("shows vLLM adding a count to each chunk and changing nothing else", func() {
		for _, ev := range events("stream-running") {
			if strings.Contains(ev, "[DONE]") {
				continue
			}
			_, _, ok := counts(ev)
			Expect(ok).To(BeTrue(), ev)
		}
		for _, name := range []string{"stream-final-only", "stream-no-usage", "stream-running-without-include"} {
			for _, ev := range events(name) {
				if _, _, ok := counts(ev); ok {
					Expect(ev).To(ContainSubstring(`"choices":[]`), name)
				}
			}
		}
	})

	// The caller's stream is compared with a second recording, of the same request sent without the option, and not with
	// anything this repository computes.
	// Mutations that turn this red: skip clientWriter, or drop the usage chunk of a caller who asked for it.
	It("gives the caller the bytes vLLM sends to a request without the option", func() {
		same := func(s string) string { return wireCreated.ReplaceAllString(s, `"created":0`) }
		final, _ := wire("stream-final-only").body()
		withoutChunk := ""
		for _, ev := range events("stream-final-only") {
			if _, _, ok := counts(ev); !ok {
				withoutChunk += ev
			}
		}
		running, _ := wire("stream-running").body()
		for extra, want := range map[string]string{
			``: withoutChunk, `,"stream_options":{"include_usage":false}`: withoutChunk,
			askFinal: final, askBoth: running,
		} {
			up := newWireReplay(answering(wire("stream-running"), wire("stream-final-only")))
			got := ask(serve(engine(up.url(), "vllm", true)), extra)
			Expect(same(got)).To(Equal(same(want)), extra)
			_, run, _ := streamOptions(up.sent()[0].body)
			Expect(run).To(BeTrue(), extra)
			// The final count is the one the same stream has without the option.
			chunks := events("stream-final-only")
			in, out, ok := counts(chunks[len(chunks)-2])
			Expect(ok).To(BeTrue())
			r := row()
			Expect(accuracy(r)).To(Equal(usage.AccuracyEngineFinal), extra)
			Expect([]int64{r.InputTokens, r.OutputTokens}).To(Equal([]int64{in, out}), extra)
			Expect(r.Completed).To(BeNumerically("==", 1), extra)
		}
	})

	// The server was killed in the middle of this stream.
	// Mutation that turns this red: do not send the option, and the replay answers without counts, so the row is estimated.
	It("prices a stream whose engine was killed by the last count that arrived", func() {
		all := events("cut-running")
		// A read can end inside an event, and half an event has no count to read.
		var in, out int64
		content := 0
		for _, ev := range all {
			if i, o, ok := counts(ev); ok {
				in, out = i, o
				content++
			}
		}
		Expect(out).To(BeNumerically(">", 0))
		up := newWireReplay(answering(wire("cut-running"), cutAfter("stream-final-only", 4)))
		got := ask(serve(engine(up.url(), "vllm", true)), "")
		r := row()
		Expect(accuracy(r)).To(Equal(usage.AccuracyEnginePartial))
		Expect([]int64{r.InputTokens, r.OutputTokens}).To(Equal([]int64{in, out}))
		Expect(r.CutShort).To(BeNumerically("==", 1))
		Expect(got).NotTo(ContainSubstring(`"usage"`))
		Expect(strings.Count(got, `"choices":[{`)).To(Equal(content))
	})

	// Every place a stream can be cut at, with the option and without it.
	// Mutations that turn this red: do not send the option, or read a cut stream's count as final.
	It("records each cut with the accuracy its last count allows", func() {
		running := events("stream-running")
		finish := len(running) - 3
		Expect(running[finish]).To(ContainSubstring(`"finish_reason":"length"`))
		for n := range len(running) {
			for _, counting := range []bool{true, false} {
				up := newWireReplay(answering(cutAfter("stream-running", n), cutAfter("stream-final-only", n)))
				_ = ask(serve(engine(up.url(), "vllm", counting)), "")
				r := row()
				where := fmt.Sprintf("cut after %d events, asked %v", n, counting)
				Expect(r.CutShort).To(BeNumerically("==", 1), where)
				want, in, out := usage.AccuracyUnknown, int64(0), int64(0)
				switch {
				case counting && n > 0:
					in, out, _ = counts(running[n-1])
					want = usage.AccuracyEnginePartial
					if n > finish {
						want = usage.AccuracyEngineFinal
					}
				case !counting && n == len(running)-1:
					// Only [DONE] is missing, so the usage chunk did arrive.
					in, out, _ = counts(running[n-1])
					want = usage.AccuracyEngineFinal
				case !counting && n > 1:
					want = usage.AccuracyEstimated
				}
				Expect(accuracy(r)).To(Equal(want), where)
				Expect([]int64{r.InputTokens, r.OutputTokens}).To(Equal([]int64{in, out}), where)
			}
		}
	})

	// vLLM counts each choice by itself, so the last running count of two choices is not the request's.
	// Mutation that turns this red: read a running count as the whole request's whatever the number of choices.
	It("does not call the count of one of two choices final", func() {
		all := events("stream-running-two-choices")
		up := newWireReplay(answering(cutAfter("stream-running-two-choices", len(all)-2), wire("stream-final-only")))
		_ = ask(serve(engine(up.url(), "vllm", true)), `,"n":2`)
		in, out, _ := counts(all[len(all)-3])
		_, total, _ := counts(all[len(all)-2])
		Expect(out).To(BeNumerically("<", total))
		r := row()
		Expect(accuracy(r)).To(Equal(usage.AccuracyEnginePartial))
		Expect([]int64{r.InputTokens, r.OutputTokens}).To(Equal([]int64{in, out}))

		up = newWireReplay(answering(wire("stream-running-two-choices"), wire("stream-final-only")))
		_ = ask(serve(engine(up.url(), "vllm", true)), `,"n":2`)
		r = row()
		Expect(accuracy(r)).To(Equal(usage.AccuracyEngineFinal))
		Expect(r.OutputTokens).To(Equal(total))
	})

	// One body goes to whichever engine answers, so an engine that may refuse the option keeps it out of both attempts.
	// Mutation that turns this red: ask when any engine, or the first one, is known to accept the option.
	It("asks only when a fallback accepts the option too", func() {
		for _, spare := range []bool{true, false} {
			gone := httptest.NewServer(http.NotFoundHandler())
			gone.Close()
			up := newWireReplay(answering(wire("stream-running"), wire("stream-final-only")))
			_ = ask(serve(engine(gone.URL, "first", true), engine(up.url(), "spare", spare)), "")
			Expect(up.sent()).To(HaveLen(1))
			_, run, raw := streamOptions(up.sent()[0].body)
			Expect(run).To(Equal(spare))
			if !spare {
				Expect(raw).To(Equal(`{"include_usage":true}`))
			}
			r := row()
			Expect(accuracy(r)).To(Equal(usage.AccuracyEngineFinal))
			Expect(r.Requests).To(BeNumerically("==", 1))
		}
	})
})
