package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// tritonWireDir holds what Triton 2.74.0's OpenAI frontend sent, recorded by hack/triton-wire/capture.sh.
const tritonWireDir = "testdata/triton-wire/2.74.0"

// wireExchange is one recorded request and the response as it arrived, one segment per read of the socket.
type wireExchange struct {
	Name     string `json:"name"`
	Request  string `json:"request"`
	Response []struct {
		Bytes string `json:"bytes"`
	} `json:"response"`
	// End is "complete" when the body ended by its own framing and "closed" when the server dropped the connection.
	End string `json:"end"`
}

// raw is every byte the frontend sent, headers and chunk framing included.
func (e wireExchange) raw() string {
	var b strings.Builder
	for _, s := range e.Response {
		b.WriteString(s.Bytes)
	}
	return b.String()
}

// body is the response body a client reads once the transfer framing is taken off, and whether it ended whole.
func (e wireExchange) body() (string, bool) {
	head, rest, _ := strings.Cut(e.raw(), "\r\n\r\n")
	if !strings.Contains(strings.ToLower(head), "transfer-encoding: chunked") {
		return rest, true
	}
	got, err := io.ReadAll(httputil.NewChunkedReader(strings.NewReader(rest)))
	return string(got), err == nil
}

// loadWire reads one exchange, and refuses a file whose bytes are not the ones the capture summed.
// A fixture edited by hand would otherwise still be called a capture.
func loadWire(dir, name string) (wireExchange, error) {
	var e wireExchange
	file := name + ".json"
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return e, err
	}
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return e, err
	}
	sum := sha256.Sum256(b)
	if !strings.Contains(string(sums), hex.EncodeToString(sum[:])+"  ./"+file+"\n") {
		return e, fmt.Errorf("%s is not the file SHA256SUMS records", file)
	}
	if err := json.Unmarshal(b, &e); err != nil {
		return e, err
	}
	if e.Name != name || len(e.Response) == 0 {
		return e, fmt.Errorf("%s holds no response of that name", file)
	}
	return e, nil
}

// wireReplay answers each request with a recorded exchange, writing the recorded bytes to the socket as they are.
// It is a plain listener and not an http.Server, because a server would frame the body again in its own way.
type wireReplay struct {
	ln net.Listener
	// pick chooses the exchange from the body the gateway sent.
	pick func(body []byte) wireExchange
	// beforeContent is waited before the first segment that carries generated text, and beforeUsage before the usage chunk.
	beforeContent, beforeUsage time.Duration

	mu       sync.Mutex
	requests []wireRequest
}

// wireRequest is one request the gateway sent upstream.
type wireRequest struct {
	line string
	body []byte
}

func newWireReplay(pick func([]byte) wireExchange) *wireReplay {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	r := &wireReplay{ln: ln, pick: pick}
	DeferCleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go r.serve(c)
		}
	}()
	return r
}

func (r *wireReplay) url() string { return "http://" + r.ln.Addr().String() }

// sent returns the requests the gateway sent upstream, in order.
func (r *wireReplay) sent() []wireRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]wireRequest(nil), r.requests...)
}

func (r *wireReplay) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.requests = append(r.requests, wireRequest{line: req.Method + " " + req.URL.RequestURI() + " " + req.Proto, body: body})
		r.mu.Unlock()
		e := r.pick(body)
		var parts []string
		for _, s := range e.Response {
			parts = append(parts, s.Bytes)
		}
		pause := map[int]time.Duration{}
		if r.beforeContent+r.beforeUsage > 0 {
			// A read at the capture can end inside an event or hold two, so the pauses go by events and not by reads.
			parts = strings.SplitAfter(strings.Join(parts, ""), "\n\n")
			content, use := wirePauses(parts)
			pause[content], pause[use] = r.beforeContent, r.beforeUsage
		}
		for i, s := range parts {
			time.Sleep(pause[i])
			if _, err := io.WriteString(c, s); err != nil {
				return
			}
			// A pause keeps two segments from reaching the gateway in one read, as they did not at the capture.
			time.Sleep(2 * time.Millisecond)
		}
		if e.End != "complete" {
			return
		}
	}
}

// wireContent finds a delta that carries generated text.
var wireContent = regexp.MustCompile(`"delta":\{"content":"[^"]`)

// wirePauses finds the event with the first generated text and the one with the usage, and -1 for one that is not there.
func wirePauses(events []string) (content, use int) {
	return slices.IndexFunc(events, wireContent.MatchString),
		slices.IndexFunc(events, func(ev string) bool { return strings.Contains(ev, `"choices":[]`) })
}

// wireEvents splits an event stream's body into its events, each with the blank line that ends it.
func wireEvents(body string) []string {
	var out []string
	for _, ev := range strings.SplitAfter(body, "\n\n") {
		if ev != "" {
			out = append(out, ev)
		}
	}
	return out
}

var _ = Describe("the recorded exchanges of Triton's OpenAI frontend", func() {
	wire := func(name string) wireExchange {
		e, err := loadWire(tritonWireDir, name)
		Expect(err).NotTo(HaveOccurred())
		return e
	}
	// The stand-in engine of the capture counted 18 prompt tokens and one token for each of its six pieces.
	const promptTokens, pieces = 18, 6
	const answer = "Triton answers in small pieces."

	var store *usage.Store
	// serve puts a gateway that keeps a usage ledger in front of the replay.
	serve := func(up *wireReplay) string {
		var err error
		store, err = usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
		Expect(err).NotTo(HaveOccurred())
		rec := usage.NewRecorder(store, 64, nil, nil)
		s := newAdmissionServer("", tierStandard, AdmissionOff, nil)
		u, err := url.Parse(up.url())
		Expect(err).NotTo(HaveOccurred())
		s.backendsOverride = func(string) []*url.URL { return []*url.URL{u} }
		s.RecordUsage(&UsageLedger{Store: store, Recorder: rec})
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(func() { gw.Close(); rec.Close(); _ = store.Close() })
		return gw.URL
	}
	const short = "Say something short."
	// ask sends a chat completion through the gateway and returns the response, the body read and the read's error.
	ask := func(gw, content, extra string) (*http.Response, string, error) {
		body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"` + content + `"}]` + extra + `}`
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		got, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(got), readErr
	}
	// ledger waits for the one record of the request and returns the hour's row.
	ledger := func() usage.HourlyRow {
		var row usage.HourlyRow
		Eventually(func() int64 {
			got, err := store.Hourly(context.Background(), time.Unix(0, 0), time.Now().Add(time.Hour))
			Expect(err).NotTo(HaveOccurred())
			row = usage.HourlyRow{}
			for _, r := range got {
				row.Requests += r.Requests
				row.Completed += r.Completed
				row.CutShort += r.CutShort
				row.Incomplete += r.Incomplete
				row.Failed += r.Failed
				row.EngineFinal += r.EngineFinal
				row.EnginePartial += r.EnginePartial
				row.Estimated += r.Estimated
				row.Unknown += r.Unknown
				row.InputTokens += r.InputTokens
				row.OutputTokens += r.OutputTokens
				row.ContentEvents += r.ContentEvents
			}
			return row.Requests
		}).Should(BeNumerically("==", 1))
		return row
	}
	// byUsage answers as the frontend did to each kind of request: the usage chunk only when the request asked for it.
	// So a gateway that stops asking the engine for usage is answered without one, as a live frontend would answer it.
	byUsage := func(asked, unasked string) func([]byte) wireExchange {
		with, without := wire(asked), wire(unasked)
		return func(body []byte) wireExchange {
			var req struct {
				StreamOptions struct {
					IncludeUsage bool `json:"include_usage"`
				} `json:"stream_options"`
			}
			_ = json.Unmarshal(body, &req)
			if req.StreamOptions.IncludeUsage {
				return with
			}
			return without
		}
	}
	only := func(name string) func([]byte) wireExchange {
		e := wire(name)
		return func([]byte) wireExchange { return e }
	}
	// ended watches how many streaming requests ended each way, and returns the ways that gained one.
	ended := func() func() []string {
		read := func() map[string]float64 {
			now := map[string]float64{}
			for _, o := range streamOutcomes {
				now[o] = testutil.ToFloat64(streamOutcomesTotal.WithLabelValues(testTenant, testModel, o))
			}
			return now
		}
		before := read()
		return func() []string {
			var gained []string
			for o, n := range read() {
				for i := before[o]; i < n; i++ {
					gained = append(gained, o)
				}
			}
			return gained
		}
	}
	// sentAsRecorded holds the one request the gateway sent upstream to the request the capture sent for that exchange.
	// The request line is the same, and so is every field of the body but the model's name.
	// The frontend refuses a field it does not know and a model it does not serve, so only a request it was seen to
	// answer says that a live frontend would have given the replayed answer.
	// The name differs because this suite's deployment serves another model than the capture's stand-in.
	sentAsRecorded := func(up *wireReplay, name string) {
		GinkgoHelper()
		sent := up.sent()
		Expect(sent).To(HaveLen(1))
		head, recorded, _ := strings.Cut(wire(name).Request, "\r\n\r\n")
		line, _, _ := strings.Cut(head, "\r\n")
		Expect(sent[0].line).To(Equal(line))
		var want map[string]json.RawMessage
		Expect(json.Unmarshal([]byte(recorded), &want)).To(Succeed())
		want["model"] = json.RawMessage(`"` + testModel + `"`)
		wantJSON, err := json.Marshal(want)
		Expect(err).NotTo(HaveOccurred())
		Expect(sent[0].body).To(MatchJSON(wantJSON))
	}

	// Every file of the fixture is the one the capture summed, the identity and the server's log included.
	It("holds every file its checksums name, and no exchange they do not", func() {
		sums, err := os.ReadFile(filepath.Join(tritonWireDir, "SHA256SUMS"))
		Expect(err).NotTo(HaveOccurred())
		named := map[string]bool{"SHA256SUMS": true}
		for _, l := range strings.Split(strings.TrimSpace(string(sums)), "\n") {
			want, file, ok := strings.Cut(l, "  ")
			Expect(ok).To(BeTrue(), l)
			file = strings.TrimPrefix(file, "./")
			b, err := os.ReadFile(filepath.Join(tritonWireDir, file))
			Expect(err).NotTo(HaveOccurred())
			sum := sha256.Sum256(b)
			Expect(hex.EncodeToString(sum[:])).To(Equal(want), file)
			named[file] = true
		}
		Expect(named).To(HaveKey("identity.txt"))
		Expect(named).To(HaveKey("server.log"))
		entries, err := os.ReadDir(tritonWireDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(len(named)))
		for _, e := range entries {
			Expect(named).To(HaveKey(e.Name()))
		}
	})

	// The capture says how each exchange ended, and Go's own reading of the framing has to agree.
	// A body called complete ends exactly at its framing's end, and one called closed stops inside it.
	It("holds bodies whose framing agrees with how the capture says they ended", func() {
		entries, err := os.ReadDir(tritonWireDir)
		Expect(err).NotTo(HaveOccurred())
		seen := map[string]int{}
		for _, f := range entries {
			name, isExchange := strings.CutSuffix(f.Name(), ".json")
			if !isExchange {
				continue
			}
			e := wire(name)
			resp, err := http.ReadResponse(bufio.NewReader(strings.NewReader(e.raw())), nil)
			Expect(err).NotTo(HaveOccurred(), name)
			rest, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			seen[e.End]++
			switch e.End {
			case "complete":
				Expect(readErr).NotTo(HaveOccurred(), name)
				_, whole := e.body()
				Expect(whole).To(BeTrue(), name)
				// Nothing follows the framing's end: the raw bytes are the headers and exactly this body.
				if resp.ContentLength >= 0 {
					Expect(int64(len(rest))).To(Equal(resp.ContentLength), name)
					Expect(e.raw()).To(HaveSuffix(string(rest)), name)
				} else {
					Expect(e.raw()).To(HaveSuffix("\r\n0\r\n\r\n"), name)
				}
			case "closed":
				Expect(readErr).To(MatchError(io.ErrUnexpectedEOF), name)
			default:
				Fail(name + " ended " + e.End)
			}
		}
		Expect(seen).To(Equal(map[string]int{"complete": 10, "closed": 3}))
	})

	// Mutation that turns this red: drop the checksum comparison in loadWire.
	It("refuses a fixture file that is not the one the capture summed", func() {
		dir := GinkgoT().TempDir()
		for _, f := range []string{"SHA256SUMS", "chat-json.json"} {
			b, err := os.ReadFile(filepath.Join(tritonWireDir, f))
			Expect(err).NotTo(HaveOccurred())
			if f != "SHA256SUMS" {
				b = bytes.Replace(b, []byte(`completion_tokens\":6`), []byte(`completion_tokens\":7`), 1)
			}
			Expect(os.WriteFile(filepath.Join(dir, f), b, 0o600)).To(Succeed())
		}
		_, err := loadWire(dir, "chat-json")
		Expect(err).To(MatchError(ContainSubstring("not the file SHA256SUMS records")))
		_, err = loadWire(tritonWireDir, "chat-json")
		Expect(err).NotTo(HaveOccurred())
	})

	// The frontend refuses a request with a field it does not know, and the recorded 422 names the field.
	// That is why the gateway may add nothing to a request beyond what a captured request was accepted with.
	It("holds the frontend's refusal of an unknown field and of a priority", func() {
		for field, name := range map[string]string{"wire_unknown_field": "error-unknown-field", "priority": "error-priority-field"} {
			e := wire(name)
			Expect(e.raw()).To(HavePrefix("HTTP/1.1 422 "))
			body, _ := e.body()
			Expect(body).To(ContainSubstring(`"type":"extra_forbidden","loc":["body","` + field + `"]`))
		}
	})

	// Mutations that turn this red: skip requestUsage (the replay then answers without usage and the record has no
	// engine count), or count the role-only first event as content (the first content then comes before the pause).
	It("serves a whole stream: status, first content, the engine's usage and the end", func() {
		up := newWireReplay(byUsage("chat-stream-usage", "chat-stream-no-usage"))
		up.beforeContent, up.beforeUsage = 150*time.Millisecond, 400*time.Millisecond
		content, use := wirePauses(strings.SplitAfter(wire("chat-stream-usage").raw(), "\n\n"))
		Expect([]int{content, use}).To(Equal([]int{1, pieces + 1}), "both pauses have their place")
		gw := serve(up)
		n0, sum0 := histSample(timeToFirstContent, testTenant, testModel)
		gaps0, _ := histSample(interChunkGap, testTenant, testModel)
		how := ended()

		resp, got, readErr := ask(gw, short, `,"stream":true,"stream_options":{"include_usage":true}`)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(resp.Header.Get("Content-Type")).To(Equal("text/event-stream; charset=utf-8"))
		want, whole := wire("chat-stream-usage").body()
		Expect(whole).To(BeTrue())
		Expect(got).To(Equal(want), "the client reads the frontend's body byte for byte")
		Expect(got).To(HaveSuffix("data: [DONE]\n\n"))

		row := ledger()
		Expect(row.Completed).To(BeNumerically("==", 1))
		Expect(row.EngineFinal).To(BeNumerically("==", 1))
		Expect(row.InputTokens).To(BeNumerically("==", promptTokens))
		Expect(row.OutputTokens).To(BeNumerically("==", pieces))

		n1, sum1 := histSample(timeToFirstContent, testTenant, testModel)
		Expect(n1 - n0).To(BeNumerically("==", 1))
		Expect(sum1-sum0).To(BeNumerically(">=", 0.15), "the role-only first event is not the first content")
		Expect(sum1-sum0).To(BeNumerically("<", 0.4), "the first content is timed when it is sent, not when the stream ends")
		// The frontend puts its last piece in the event that carries finish_reason, and that piece is content too.
		gaps1, _ := histSample(interChunkGap, testTenant, testModel)
		Expect(gaps1 - gaps0).To(BeNumerically("==", pieces-1))
		Eventually(how).Should(Equal([]string{streamComplete}))

		sentAsRecorded(up, "chat-stream-usage")
	})

	// The frontend's model list names the model and says nothing of what was loaded: no root, no revision, no parent.
	// So a served revision check of a Triton engine gets a name from the engine and its artifact from elsewhere.
	It("reads the frontend's model list as a name without an artifact", func() {
		e := wire("models")
		Expect(e.raw()).To(HavePrefix("HTTP/1.1 200 "))
		body, _ := e.body()
		list, err := readServedModels(strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		Expect(list).To(Equal([]servedModel{{ID: "qwen"}}))
	})

	// Mutation that turns this red: skip clientWriter, so the usage chunk the caller did not ask for reaches it.
	for _, opt := range []string{``, `,"stream_options":{"include_usage":false}`} {
		It("meters a stream whose caller did not ask for usage, and keeps the usage chunk from it: "+opt, func() {
			up := newWireReplay(byUsage("chat-stream-usage", "chat-stream-no-usage"))
			gw := serve(up)
			resp, got, readErr := ask(gw, short, `,"stream":true`+opt)
			Expect(readErr).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			// The gateway asked for usage on the caller's behalf, so the frontend's answer is the one with the chunk.
			sentAsRecorded(up, "chat-stream-usage")

			full, _ := wire("chat-stream-usage").body()
			events := wireEvents(full)
			// The recorded stream is the role event, six pieces, the usage chunk and [DONE].
			Expect(events).To(HaveLen(pieces + 3))
			usageChunk := events[len(events)-2]
			Expect(usageChunk).To(ContainSubstring(`"choices":[]`))
			Expect(got).To(Equal(strings.Replace(full, usageChunk, "", 1)), "every other event reaches the caller as it was sent")
			Expect(got).NotTo(ContainSubstring(`"prompt_tokens"`))

			row := ledger()
			Expect(row.Completed).To(BeNumerically("==", 1))
			Expect(row.EngineFinal).To(BeNumerically("==", 1))
			Expect(row.InputTokens).To(BeNumerically("==", promptTokens))
			Expect(row.OutputTokens).To(BeNumerically("==", pieces))
		})
	}

	// The frontend ends a stream that max_tokens stopped with finish_reason "stop", so the gateway can only call it
	// complete; the engine's count is what says how short it was.
	It("meters a stream that max_tokens ended", func() {
		up := newWireReplay(only("chat-stream-max-tokens"))
		gw := serve(up)
		resp, got, readErr := ask(gw, short, `,"max_tokens":2,"stream":true,"stream_options":{"include_usage":true}`)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		sentAsRecorded(up, "chat-stream-max-tokens")
		Expect(got).To(ContainSubstring(`"finish_reason":"stop"`))
		row := ledger()
		Expect(row.Completed).To(BeNumerically("==", 1))
		Expect(row.InputTokens).To(BeNumerically("==", promptTokens))
		Expect(row.OutputTokens).To(BeNumerically("==", 2))
	})

	It("serves and meters a completion that does not stream", func() {
		up := newWireReplay(only("chat-json"))
		gw := serve(up)
		resp, got, readErr := ask(gw, short, ``)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		want, _ := wire("chat-json").body()
		Expect(got).To(Equal(want))
		Expect(got).To(ContainSubstring(`"content":"` + answer + `"`))
		sentAsRecorded(up, "chat-json")
		row := ledger()
		Expect(row.Completed).To(BeNumerically("==", 1))
		Expect(row.EngineFinal).To(BeNumerically("==", 1))
		Expect(row.InputTokens).To(BeNumerically("==", promptTokens))
		Expect(row.OutputTokens).To(BeNumerically("==", pieces))
	})

	// The frontend's error bodies are FastAPI's {"detail": ...} and not OpenAI's {"error": ...}.
	// The gateway passes the engine's status and body on as they are and records the request as failed.
	// Each refusal is replayed to the request that drew it, sent through the gateway.
	// The unknown model is the exception: the gateway refuses a model it does not route before any engine is asked,
	// so that capture only shows what the frontend's own 400 looks like.
	for name, c := range map[string]struct {
		content, extra string
		status         int
		// outcome is how a streaming request ended for the SLO, empty for a request that did not stream.
		outcome string
	}{
		"error-unknown-field": {short, `,"wire_unknown_field":1,"stream":true,"stream_options":{"include_usage":true}`, http.StatusUnprocessableEntity, streamCallerError},
		"error-unknown-model": {short, `,"stream":true,"stream_options":{"include_usage":true}`, http.StatusBadRequest, streamCallerError},
		"error-two-choices":   {short, `,"n":2,"stream":true,"stream_options":{"include_usage":true}`, http.StatusBadRequest, streamCallerError},
		"error-engine-json":   {"WIRE-FAIL-FIRST", ``, http.StatusInternalServerError, ""},
	} {
		It("passes on the frontend's refusal as it was sent: "+name, func() {
			up := newWireReplay(only(name))
			gw := serve(up)
			how := ended()
			resp, got, readErr := ask(gw, c.content, c.extra)
			Expect(readErr).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(c.status))
			if name == "error-unknown-model" {
				// The gateway's request names a routed model, so it is not the one that drew this answer.
				Expect(wire(name).Request).To(ContainSubstring(`"model":"absent"`))
			} else {
				sentAsRecorded(up, name)
			}
			want, _ := wire(name).body()
			Expect(got).To(Equal(want))
			Expect(got).To(HavePrefix(`{"detail":`))
			row := ledger()
			Expect(row.Failed).To(BeNumerically("==", 1))
			Expect(row.Completed + row.CutShort).To(BeNumerically("==", 0))
			Expect(row.InputTokens + row.OutputTokens).To(BeNumerically("==", 0))
			if c.outcome != "" {
				Expect(how()).To(Equal([]string{c.outcome}))
			} else {
				Expect(how()).To(BeEmpty())
			}
		})
	}

	// The frontend sends no error event when its engine fails under a stream.
	// It has already answered 200, so it drops the connection, exactly as a killed server does.
	// Mutation that turns this red: record a stream as completed whatever its end.
	for name, want := range map[string]struct{ prompt, content, outcome string }{
		"error-engine-stream-first": {"WIRE-FAIL-FIRST", "", streamCutBeforeContent},
		"error-engine-stream-mid":   {"WIRE-FAIL-MID", "Triton answers in", streamCutAfterContent},
		"cut-server-killed":         {"WIRE-SLOW", "Triton answers in", streamCutAfterContent},
	} {
		It("records a stream the frontend dropped as cut short, never as complete: "+name, func() {
			e := wire(name)
			Expect(e.End).To(Equal("closed"))
			partial, whole := e.body()
			Expect(whole).To(BeFalse(), "the recorded body stops inside its framing")
			Expect(partial).NotTo(ContainSubstring("[DONE]"))
			Expect(partial).NotTo(ContainSubstring(`"error"`))

			up := newWireReplay(only(name))
			gw := serve(up)
			how := ended()
			resp, got, readErr := ask(gw, want.prompt, `,"stream":true,"stream_options":{"include_usage":true}`)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			sentAsRecorded(up, name)
			Expect(readErr).To(HaveOccurred(), "the caller's read ends in an error, not a clean end")
			Eventually(how).Should(Equal([]string{want.outcome}))
			Expect(got).NotTo(ContainSubstring("[DONE]"))
			var text strings.Builder
			for _, ev := range wireEvents(got) {
				var c struct {
					Choices []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
					} `json:"choices"`
				}
				if json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSpace(ev), "data: ")), &c) == nil && len(c.Choices) > 0 {
					text.WriteString(c.Choices[0].Delta.Content)
				}
			}
			Expect(text.String()).To(Equal(want.content))

			row := ledger()
			Expect(row.CutShort).To(BeNumerically("==", 1))
			Expect(row.Completed).To(BeNumerically("==", 0))
			Expect(row.EngineFinal).To(BeNumerically("==", 0))
		})
	}
})
