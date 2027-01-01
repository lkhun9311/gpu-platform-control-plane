package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// These run the handler behind a real httptest.Server, as the cut-short specs do, because only a real server lets a
// stream end in ReverseProxy's abort panic.
var _ = Describe("the usage ledger", func() {
	const frame = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"
	const prompt = 21
	streamBody := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`

	// vllmLike answers like vLLM: n content events, then a usage chunk only when the request asked for one.
	vllmLike := func(n int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				StreamOptions struct {
					IncludeUsage bool `json:"include_usage"`
				} `json:"stream_options"`
			}
			_ = json.Unmarshal(raw, &req)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Repeat(frame, n)))
			if req.StreamOptions.IncludeUsage {
				_, _ = fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\n", prompt, n)
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		}
	}

	var store *usage.Store
	var dbPath string
	// serve puts a gateway keeping a usage ledger in front of the given backends, tried in order.
	serve := func(configure func(*Server), backends ...string) string {
		var err error
		dbPath = filepath.Join(GinkgoT().TempDir(), "usage.db")
		store, err = usage.Open(dbPath)
		Expect(err).NotTo(HaveOccurred())
		rec := usage.NewRecorder(store, 64, nil, nil)
		s := newAdmissionServer("", tierStandard, AdmissionOff, nil)
		s.backendsOverride = func(string) []*url.URL {
			urls := make([]*url.URL, 0, len(backends))
			for _, b := range backends {
				u, err := url.Parse(b)
				Expect(err).NotTo(HaveOccurred())
				urls = append(urls, u)
			}
			return urls
		}
		s.RecordUsage(&UsageLedger{Store: store, Recorder: rec})
		if configure != nil {
			configure(s)
		}
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(func() { gw.Close(); rec.Close(); _ = store.Close() })
		return gw.URL
	}
	backend := func(h http.HandlerFunc) string {
		up := httptest.NewServer(h)
		DeferCleanup(up.Close)
		return up.URL
	}
	// sendRead returns the response and the body the client received.
	sendRead := func(gw, body, rid string) (*http.Response, string) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		if rid != "" {
			req.Header.Set("X-Request-Id", rid)
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(got)
	}
	send := func(gw, body, rid string) *http.Response {
		resp, _ := sendRead(gw, body, rid)
		return resp
	}
	// rows waits until the ledger holds want requests and returns its rows, summed across hours.
	rows := func(want int64) usage.HourlyRow {
		var sum usage.HourlyRow
		Eventually(func() int64 {
			got, err := store.Hourly(context.Background(), time.Unix(0, 0), time.Now().Add(time.Hour))
			Expect(err).NotTo(HaveOccurred())
			sum = usage.HourlyRow{}
			for _, r := range got {
				sum.Tenant, sum.Model = r.Tenant, r.Model
				sum.Requests += r.Requests
				sum.Completed += r.Completed
				sum.CutShort += r.CutShort
				sum.Incomplete += r.Incomplete
				sum.Refused += r.Refused
				sum.Failed += r.Failed
				sum.EngineFinal += r.EngineFinal
				sum.EnginePartial += r.EnginePartial
				sum.Estimated += r.Estimated
				sum.Unknown += r.Unknown
				sum.InputTokens += r.InputTokens
				sum.OutputTokens += r.OutputTokens
				sum.ContentEvents += r.ContentEvents
			}
			return sum.Requests
		}).Should(Equal(want))
		// Nothing more arrives afterwards: a second record for the same request would land within this window.
		Consistently(func() int64 {
			got, _ := store.Hourly(context.Background(), time.Unix(0, 0), time.Now().Add(time.Hour))
			var n int64
			for _, r := range got {
				n += r.Requests
			}
			return n
		}, 200*time.Millisecond).Should(Equal(want))
		return sum
	}

	// Mutation that turns this red: skip requestUsage, so the engine is never asked for its usage chunk and the record
	// is counted rather than the engine's.
	It("records a completed stream with the engine's own counts, having asked the engine for them", func() {
		gw := serve(nil, backend(vllmLike(37)))
		Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusOK))
		got := rows(1)
		Expect(got.Tenant).To(Equal(testTenant))
		Expect(got.Model).To(Equal(testModel))
		Expect(got.Completed).To(BeNumerically("==", 1))
		Expect(got.InputTokens).To(BeNumerically("==", prompt))
		Expect(got.OutputTokens).To(BeNumerically("==", 37))
		Expect(got.EngineFinal).To(BeNumerically("==", 1))
	})

	// Mutation that turns this red: leave CachedInputTokens out of what finish copies from the reading.
	for details, want := range map[string]any{
		`,"prompt_tokens_details":{"cached_tokens":16}`: int64(16),
		`,"prompt_tokens_details":{"cached_tokens":0}`:  int64(0),
		``: nil,
	} {
		It("records the cached input tokens the engine reported: "+details, func() {
			gw := serve(nil, backend(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "%sdata: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":1%s}}\n\ndata: [DONE]\n\n", frame, prompt, details)
			}))
			Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusOK))
			rows(1)
			page, err := store.After(context.Background(), 0, 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Records).To(HaveLen(1))
			if want == nil {
				Expect(page.Records[0].CachedInputTokens).To(BeNil())
				return
			}
			Expect(page.Records[0].CachedInputTokens).To(HaveValue(Equal(want)))
		})
	}

	// The ledger's count must not depend on a client option, and a caller that did not ask for the usage chunk must not
	// receive it, whether it said false or nothing.
	// This replaces a spec that pinned the opposite: include_usage false left the engine unasked and the input unknown.
	// Mutations that turn this red: leave a caller's false alone (no engine count), or skip clientWriter (the chunk
	// leaks to the caller).
	for _, opt := range []string{`,"stream_options":{"include_usage":false}`, ``, `,"stream_options":{}`} {
		It("asks the engine for usage and keeps the chunk from a caller who did not ask: "+opt, func() {
			gw := serve(nil, backend(vllmLike(9)))
			body := strings.Replace(streamBody, `"stream":true`, `"stream":true`+opt, 1)
			resp, client := sendRead(gw, body, "")
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(client).NotTo(ContainSubstring(`"usage"`))
			Expect(strings.Count(client, frame)).To(Equal(9))
			Expect(client).To(HaveSuffix("data: [DONE]\n\n"))
			got := rows(1)
			Expect(got.InputTokens).To(BeNumerically("==", prompt))
			Expect(got.OutputTokens).To(BeNumerically("==", 9))
			Expect(got.EngineFinal).To(BeNumerically("==", 1))
		})
	}

	// A lax boolean field reads 1 and "true" as true, so an engine would stream these bodies while the gateway, which
	// reads only the literal, never asked it for its usage: the stream was served and recorded with no token count.
	// Mutation that turns this red: forward a body whose stream field is not true, false or null.
	for _, value := range []string{`1`, `"true"`, `"yes"`} {
		It("refuses a stream field the engine could read differently, before any backend: "+value, func() {
			var reached atomic.Int32
			gw := serve(nil, backend(func(w http.ResponseWriter, r *http.Request) {
				reached.Add(1)
				vllmLike(37)(w, r)
			}))
			body := strings.Replace(streamBody, `"stream":true`, `"stream":`+value, 1)
			Expect(send(gw, body, "").StatusCode).To(Equal(http.StatusBadRequest))
			Expect(reached.Load()).To(BeZero())
			// The literal still streams and is still recorded with the engine's counts.
			Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusOK))
			Eventually(func() int64 {
				got, err := store.Hourly(context.Background(), time.Unix(0, 0), time.Now().Add(time.Hour))
				Expect(err).NotTo(HaveOccurred())
				var out int64
				for _, r := range got {
					Expect(r.Estimated).To(BeZero())
					out += r.OutputTokens
				}
				return out
			}).Should(BeNumerically("==", 37))
		})
	}

	// An engine that sends its whole stream at once may declare its length, and that length counts the usage chunk.
	// The caller who did not ask gets the stream without it, so a passed-on Content-Length promises bytes that never
	// come, and the client reads an unexpected EOF.
	// Mutation that turns this red: pass the upstream Content-Length through while the chunk is stripped.
	It("does not pass on a Content-Length that counted the usage chunk it stripped", func() {
		var stream strings.Builder
		stream.WriteString(strings.Repeat(frame, 3))
		fmt.Fprintf(&stream, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":3}}\n\n", prompt)
		stream.WriteString("data: [DONE]\n\n")
		gw := serve(nil, backend(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Length", fmt.Sprint(stream.Len()))
			_, _ = w.Write([]byte(stream.String()))
		}))
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw+"/v1/chat/completions", strings.NewReader(streamBody))
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		client, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(string(client)).NotTo(ContainSubstring(`"usage"`))
		Expect(strings.Count(string(client), frame)).To(Equal(3))
		Expect(string(client)).To(HaveSuffix("data: [DONE]\n\n"))
		if cl := resp.Header.Get("Content-Length"); cl != "" {
			Expect(cl).To(Equal(fmt.Sprint(len(client))))
		}
		Expect(rows(1).InputTokens).To(BeNumerically("==", prompt))
	})

	It("passes the usage chunk to a caller who asked for it", func() {
		gw := serve(nil, backend(vllmLike(2)))
		body := strings.Replace(streamBody, `"stream":true`, `"stream":true,"stream_options":{"include_usage":true}`, 1)
		_, client := sendRead(gw, body, "")
		Expect(client).To(ContainSubstring(`"usage":{"prompt_tokens":21`))
		Expect(rows(1).InputTokens).To(BeNumerically("==", prompt))
	})

	// A success status goes out before the first token, so it cannot say the engine finished.
	// Mutation that turns this red: call any 2xx response completed.
	It("records a stream that ended with no [DONE] and no finish_reason as incomplete, with events and no tokens", func() {
		gw := serve(nil, backend(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Repeat(frame, 5)))
		}))
		Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusOK))
		got := rows(1)
		Expect(got.Incomplete).To(BeNumerically("==", 1))
		Expect(got.Completed).To(BeNumerically("==", 0))
		Expect(got.Estimated).To(BeNumerically("==", 1))
		Expect(got.ContentEvents).To(BeNumerically("==", 5))
		Expect(got.OutputTokens).To(BeNumerically("==", 0))
	})

	// An engine that reports an error inside a 200 stream and then sends [DONE] did not serve the request.
	// Mutation that turns this red: drop the engineError case from recordOutcome.
	It("records a stream that carried an engine error event as failed, though [DONE] followed", func() {
		gw := serve(nil, backend(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame + "data: {\"error\":{\"message\":\"engine died\",\"code\":500}}\n\ndata: [DONE]\n\n"))
		}))
		Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusOK))
		got := rows(1)
		Expect(got.Failed).To(BeNumerically("==", 1))
		Expect(got.Completed).To(BeNumerically("==", 0))
	})

	// An engine told to stop closes its streams with finish_reason "abort", a usage object and [DONE].
	// Mutation that turns this red: drop EngineAborted from the call of recordOutcome.
	It("records a stream the engine aborted as incomplete, with the engine's own count", func() {
		gw := serve(nil, backend(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(frame + "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"\"},\"finish_reason\":\"abort\"}]}\n\n" +
				"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":180}}\n\ndata: [DONE]\n\n"))
		}))
		Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusOK))
		got := rows(1)
		Expect(got.Incomplete).To(BeNumerically("==", 1))
		Expect(got.Completed).To(BeNumerically("==", 0))
		Expect(got.OutputTokens).To(BeNumerically("==", 180))
	})

	// A request for two choices whose stream finished one and closed did not complete.
	// Mutation that turns this red: drop the ExpectChoices call from requestUsage.
	It("records an n=2 stream that finished only one choice before closing as incomplete", func() {
		gw := serve(nil, backend(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":\"stop\"}]}\n\n"))
		}))
		body := strings.Replace(streamBody, `"stream":true`, `"stream":true,"n":2`, 1)
		Expect(send(gw, body, "").StatusCode).To(Equal(http.StatusOK))
		got := rows(1)
		Expect(got.Incomplete).To(BeNumerically("==", 1))
		Expect(got.Completed).To(BeNumerically("==", 0))
	})

	// A 200 with no body at all is not a served completion.
	// Mutation that turns this red: report an undecided meter as whole.
	It("records a 200 with an empty body as incomplete", func() {
		gw := serve(nil, backend(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusOK))
		got := rows(1)
		Expect(got.Incomplete).To(BeNumerically("==", 1))
		Expect(got.Completed).To(BeNumerically("==", 0))
	})

	// The request id comes from a header and the model from the body, so both are bounded before they are stored.
	// Mutation that turns this red: store the caller's request id as it came.
	It("stores the hash of a caller's overlong request id", func() {
		gw := serve(nil, backend(vllmLike(1)))
		send(gw, streamBody, strings.Repeat("r", 4000))
		rows(1)
		db, err := sql.Open("sqlite", dbPath)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = db.Close() }()
		var id string
		Expect(db.QueryRow(`SELECT request_id FROM usage_records`).Scan(&id)).To(Succeed())
		Expect(id).To(Equal(StoredRequestID(strings.Repeat("r", 4000))))
	})

	// The row carries the trace id of a sampled request span, which is how a reader of the ledger finds its trace,
	// and nothing for an unsampled one, whose id no backend would hold.
	// Mutation that turns this red: drop the traceOf call in the handler, or the IsSampled condition.
	for _, sampled := range []bool{true, false} {
		It(fmt.Sprintf("stores the request's trace id only when its span is sampled (sampled: %v)", sampled), func() {
			const callerTrace = "0af7651916cd43dd8448eb211c80319c"
			gw := serve(func(s *Server) {
				s.TrustClientTraceContext = true
				sampler := sdktrace.ParentBased(sdktrace.AlwaysSample())
				if !sampled {
					sampler = sdktrace.NeverSample()
				}
				s.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSampler(sampler))
			}, backend(vllmLike(1)))
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw+"/v1/chat/completions", strings.NewReader(streamBody))
			req.Header.Set("Authorization", "Bearer "+testKey)
			req.Header.Set("Traceparent", "00-"+callerTrace+"-b7ad6b7169203331-01")
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			rows(1)
			page, err := store.After(context.Background(), 0, 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Records).To(HaveLen(1))
			if sampled {
				Expect(page.Records[0].TraceID).To(Equal(callerTrace))
			} else {
				Expect(page.Records[0].TraceID).To(BeEmpty())
			}
		})
	}

	// The model comes from a JSON body, which can spell any character, and a reader that copies the ledger into a text
	// column of another store cannot hold a NUL.
	// Every other character is kept, because a price is looked up by the name.
	// Mutation that turns this red: record the bounded name without usage.StorableModel.
	It("stores a model name in a form every reader of the export can hold", func() {
		gw := serve(nil, backend(vllmLike(1)))
		send(gw, strings.Replace(streamBody, testModel, `x\u0000y\tz`, 1), "")
		rows(1)
		page, err := store.After(context.Background(), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Records).To(HaveLen(1))
		Expect(page.Records[0].Model).To(Equal("x\uFFFDy\tz"))
		out, err := json.Marshal(page)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).NotTo(ContainSubstring(`\u0000`))
	})

	// A replacement is three bytes where the character was one, so the bound is applied to what is stored.
	// Mutation that turns this red: replace after the cut without cutting again.
	It("keeps a model name within the bound after a replacement", func() {
		gw := serve(nil, backend(vllmLike(1)))
		send(gw, strings.Replace(streamBody, testModel, strings.Repeat(`\u0000`, usage.MaxIDBytes+10), 1), "")
		rows(1)
		page, err := store.After(context.Background(), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Records).To(HaveLen(1))
		Expect(page.Records[0].Model).To(Equal(strings.Repeat("�", usage.MaxIDBytes/3)))
	})

	// The request id is what the caller and the upstream correlate on, so it is stored as it was sent.
	// Mutation that turns this red: replace the tab of a request id.
	It("stores a request id with a tab as the caller sent it", func() {
		gw := serve(nil, backend(vllmLike(1)))
		send(gw, streamBody, "a\tb")
		rows(1)
		page, err := store.After(context.Background(), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Records).To(HaveLen(1))
		Expect(page.Records[0].RequestID).To(Equal("a\tb"))
	})

	// The engine served the model the caller named, so its price is that name's, however much of the name the record
	// keeps.
	// The cut name may be priced differently or not at all, and either way the cost would not be what was served.
	// Mutation that turns this red: price the record by its stored model, the name cut to the bound.
	for _, cutPriced := range []bool{true, false} {
		It(fmt.Sprintf("prices an overlong model by its full name, not the cut one (cut name priced: %v)", cutPriced), func() {
			long := strings.Repeat("m", usage.MaxIDBytes+44)
			gw := serve(func(s *Server) {
				s.usage.Prices = usage.Prices{long: {OutputUSDPerMillion: 2, Source: "full name"}}
				if cutPriced {
					s.usage.Prices[long[:usage.MaxIDBytes]] = usage.Price{OutputUSDPerMillion: 1000, Source: "cut name"}
				}
			}, backend(vllmLike(3)))
			send(gw, strings.Replace(streamBody, testModel, long, 1), "")
			Expect(rows(1).EngineFinal).To(BeNumerically("==", 1))
			db, err := sql.Open("sqlite", dbPath)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = db.Close() }()
			var model, source string
			var cost sql.NullFloat64
			Expect(db.QueryRow(`SELECT model, cost_usd, price_source FROM usage_records`).Scan(&model, &cost, &source)).To(Succeed())
			Expect(model).To(Equal(long[:usage.MaxIDBytes]))
			Expect(cost.Valid).To(BeTrue())
			Expect(cost.Float64).To(BeNumerically("~", 3*2/1e6, 1e-12))
			Expect(source).To(Equal("full name"))
		})
	}

	// Mutation that turns this red: meter nothing on a stream without a usage chunk, so a cut stream shows no events.
	It("records a stream cut short with the events that reached the client and its real outcome", func() {
		gw := serve(nil, backend(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Repeat(frame, 6)))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}))
		send(gw, streamBody, "")
		got := rows(1)
		Expect(got.CutShort).To(BeNumerically("==", 1))
		Expect(got.Completed).To(BeNumerically("==", 0))
		Expect(got.ContentEvents).To(BeNumerically("==", 6))
		Expect(got.OutputTokens).To(BeNumerically("==", 0))
	})

	// Mutation that turns this red: finish the usage trace only on the proxy path, so a refusal leaves no record.
	It("records a refused request with its status and no tokens", func() {
		var hits atomic.Int64
		gw := serve(func(s *Server) { s.admitter = refuseAll{} }, backend(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			vllmLike(5)(w, r)
		}))
		Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusTooManyRequests))
		got := rows(1)
		Expect(got.Refused).To(BeNumerically("==", 1))
		Expect(got.InputTokens + got.OutputTokens).To(BeNumerically("==", 0))
		Expect(hits.Load()).To(BeNumerically("==", 0))
	})

	// The gateway retries a backend it could not reach, and the request is one record carrying the answer the client
	// got, not one per attempt.
	It("records a request the gateway retried on a second backend once", func() {
		gw := serve(nil, refusingURL, backend(vllmLike(12)))
		Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusOK))
		got := rows(1)
		Expect(got.Completed).To(BeNumerically("==", 1))
		Expect(got.OutputTokens).To(BeNumerically("==", 12))
		Expect(got.InputTokens).To(BeNumerically("==", prompt))
	})

	// A client that retries with the same X-Request-Id was served twice, so it is recorded twice; keying the ledger on
	// the caller's id would let a client be served for free by reusing one.
	// Mutation that turns this red: take the entry id from the caller's X-Request-Id.
	It("records a client's retry under the same request id as the second serving it was", func() {
		gw := serve(nil, backend(vllmLike(4)))
		send(gw, streamBody, "same-id")
		send(gw, streamBody, "same-id")
		got := rows(2)
		Expect(got.OutputTokens).To(BeNumerically("==", 8))
	})

	// The report names every tenant, so with no token configured it is refused, and with one it demands it.
	// Mutation that turns this red: serve /usage open when no token is set, as /metrics is.
	It("serves /usage only with a token, and the tenant's totals at the cost recorded", func() {
		gw := serve(func(s *Server) {
			s.usage.Prices = usage.Prices{testModel: {OutputUSDPerMillion: 2, Source: "test"}}
		}, backend(vllmLike(3)))
		send(gw, streamBody, "")
		rows(1)
		rec := usage.NewRecorder(store, 1, nil, nil)
		DeferCleanup(rec.Close)
		s := &Server{usage: &UsageLedger{Store: store, Recorder: rec}}
		get := func(token string) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/usage", nil)
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			s.MetricsHandler().ServeHTTP(rr, req)
			return rr
		}
		Expect(get("").Code).To(Equal(http.StatusServiceUnavailable))
		tokenFile := filepath.Join(GinkgoT().TempDir(), "usage-token")
		Expect(os.WriteFile(tokenFile, []byte("usage-secret\n"), 0o600)).To(Succeed())
		Expect(s.RequireUsageBearerTokenFile(tokenFile)).To(Succeed())
		Expect(get("").Code).To(Equal(http.StatusUnauthorized))
		Expect(get("wrong").Code).To(Equal(http.StatusUnauthorized))
		rr := get("usage-secret")
		Expect(rr.Code).To(Equal(http.StatusOK))
		var rep usage.Report
		Expect(json.Unmarshal(rr.Body.Bytes(), &rep)).To(Succeed())
		Expect(rep.Tenants).To(HaveLen(1))
		Expect(rep.Tenants[0].OutputTokens).To(BeNumerically("==", 3))
		Expect(*rep.Tenants[0].CostUSD).To(BeNumerically("~", 3*2/1e6, 1e-12))
	})

	// The export carries every tenant's rows, so it sits behind the same token as the report.
	// Mutation that turns this red: register usage.ExportHandler on the mux without requireUsageToken.
	It("serves /usage/records only with the usage token", func() {
		gw := serve(nil, backend(vllmLike(3)))
		send(gw, streamBody, "")
		rows(1)
		rec := usage.NewRecorder(store, 1, nil, nil)
		DeferCleanup(rec.Close)
		s := &Server{usage: &UsageLedger{Store: store, Recorder: rec}}
		get := func(token string) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/usage/records?after=0", nil)
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			s.MetricsHandler().ServeHTTP(rr, req)
			return rr
		}
		Expect(get("").Code).To(Equal(http.StatusServiceUnavailable))
		tokenFile := filepath.Join(GinkgoT().TempDir(), "usage-token")
		Expect(os.WriteFile(tokenFile, []byte("usage-secret\n"), 0o600)).To(Succeed())
		Expect(s.RequireUsageBearerTokenFile(tokenFile)).To(Succeed())
		Expect(get("").Code).To(Equal(http.StatusUnauthorized))
		rr := get("usage-secret")
		Expect(rr.Code).To(Equal(http.StatusOK))
		var page usage.ExportPage
		Expect(json.Unmarshal(rr.Body.Bytes(), &page)).To(Succeed())
		Expect(page.Records).To(HaveLen(1))
		Expect(page.Records[0].OutputTokens).To(BeNumerically("==", 3))
	})

	// The metrics token covers /usage when it has none of its own, so turning the ledger on never opens it.
	It("falls back to the metrics token for /usage", func() {
		rec := usage.NewRecorder(store, 1, nil, nil)
		DeferCleanup(rec.Close)
		s := &Server{usage: &UsageLedger{Store: store, Recorder: rec}}
		tokenFile := filepath.Join(GinkgoT().TempDir(), "metrics-token")
		Expect(os.WriteFile(tokenFile, []byte("metrics-secret"), 0o600)).To(Succeed())
		Expect(s.RequireMetricsBearerTokenFile(tokenFile)).To(Succeed())
		rr := httptest.NewRecorder()
		s.MetricsHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage", nil))
		Expect(rr.Code).To(Equal(http.StatusUnauthorized))
	})
})
