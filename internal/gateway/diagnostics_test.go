package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The diagnostics route lets a chat front end that holds only a tenant key read back what the gateway did with one request.
// What must hold: the entry carries the gateway's own first-content stamp, it is found by the body's gpuaas_correlation_id, and no
// tenant can read another's entry, by correlation id or by request id.
var _ = Describe("request diagnostics", func() {
	sse := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}
	read := func(s *Server, key, id string) (int, DiagnosticsEntry) {
		r := httptest.NewRequest(http.MethodGet, DiagnosticsPath+id, nil)
		r.Header.Set("Authorization", "Bearer "+key)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		var e DiagnosticsEntry
		if rr.Code == http.StatusOK {
			Expect(json.Unmarshal(rr.Body.Bytes(), &e)).To(Succeed())
		}
		return rr.Code, e
	}

	It("returns the tenant's own entry by correlation id and by request id", func() {
		upstream := httptest.NewServer(http.HandlerFunc(sse))
		defer upstream.Close()
		s := newProxyServerWithBurst(upstream.URL, 600, 10)
		Expect(s.EnableDiagnostics(16)).To(Succeed())

		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true,"gpuaas_correlation_id":"owui-1"}`))
		Expect(rr.Code).To(Equal(http.StatusOK))
		rid := rr.Header().Get("X-Request-Id")

		code, e := read(s, testKey, "owui-1")
		Expect(code).To(Equal(http.StatusOK))
		Expect(e.RequestID).To(Equal(rid))
		Expect(e.Tenant).To(Equal(testTenant))
		Expect(e.Status).To(Equal(http.StatusOK))
		Expect(e.FirstContentMs).NotTo(BeNil())
		Expect(*e.FirstContentMs).To(BeNumerically(">=", 0))

		code, e = read(s, testKey, rid)
		Expect(code).To(Equal(http.StatusOK))
		Expect(e.Correlation).To(Equal("owui-1"))
	})

	It("hides one tenant's entry from another tenant's key", func() {
		upstream := httptest.NewServer(http.HandlerFunc(sse))
		defer upstream.Close()
		s := newProxyServerWithBurst(upstream.URL, 600, 10)
		Expect(s.EnableDiagnostics(16)).To(Succeed())
		// A second key resolving to another tenant, in the same Secret the gateway reads.
		var sec corev1.Secret
		Expect(s.Client.Get(context.Background(), types.NamespacedName{Namespace: testGatewayNS, Name: testSecret}, &sec)).To(Succeed())
		sec.Data["k-other"] = []byte("team-other")
		Expect(s.Client.Update(context.Background(), &sec)).To(Succeed())

		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true,"gpuaas_correlation_id":"owui-2"}`))
		Expect(rr.Code).To(Equal(http.StatusOK))
		rid := rr.Header().Get("X-Request-Id")

		code, _ := read(s, "k-other", "owui-2")
		Expect(code).To(Equal(http.StatusNotFound))
		code, _ = read(s, "k-other", rid)
		Expect(code).To(Equal(http.StatusNotFound))
		code, _ = read(s, "no-such-key", rid)
		Expect(code).To(Equal(http.StatusUnauthorized))
	})

	It("keeps nothing and answers 404 when diagnostics are off", func() {
		upstream := httptest.NewServer(http.HandlerFunc(sse))
		defer upstream.Close()
		s := newProxyServerWithBurst(upstream.URL, 600, 10)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true,"gpuaas_correlation_id":"owui-3"}`))
		Expect(rr.Code).To(Equal(http.StatusOK))
		code, _ := read(s, testKey, "owui-3")
		Expect(code).To(Equal(http.StatusNotFound))
	})

	It("keeps two tenants' entries apart when they chose the same request id", func() {
		d := &diagnosticsRing{size: 4, byID: map[string]int{}, byCorr: map[string]int{}}
		d.add(DiagnosticsEntry{RequestID: "same", Tenant: "t1"})
		d.add(DiagnosticsEntry{RequestID: "same", Tenant: "t2"})
		e, ok := d.lookup("t1", "same")
		Expect(ok).To(BeTrue())
		Expect(e.Tenant).To(Equal("t1"))
		e, ok = d.lookup("t2", "same")
		Expect(ok).To(BeTrue())
		Expect(e.Tenant).To(Equal("t2"))
	})

	It("does not keep a request whose caller-chosen id is over the bound", func() {
		upstream := httptest.NewServer(http.HandlerFunc(sse))
		defer upstream.Close()
		s := newProxyServerWithBurst(upstream.URL, 600, 10)
		Expect(s.EnableDiagnostics(16)).To(Succeed())
		r := authedRequest(`{"model":"` + testModel + `","stream":true}`)
		r.Header.Set("X-Request-Id", strings.Repeat("x", maxDiagnosticsIDLen+1))
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		Expect(rr.Code).To(Equal(http.StatusOK))
		Expect(s.diagnostics.entries).To(BeEmpty())
	})

	It("strips the correlation field before the engine and passes the OpenAI user field through", func() {
		var got map[string]json.RawMessage
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(json.NewDecoder(r.Body).Decode(&got)).To(Succeed())
			sse(w, r)
		}))
		defer upstream.Close()
		s := newProxyServerWithBurst(upstream.URL, 600, 10)
		Expect(s.EnableDiagnostics(16)).To(Succeed())
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true,"user":"end-user-7","gpuaas_correlation_id":"owui-9"}`))
		Expect(rr.Code).To(Equal(http.StatusOK))
		Expect(got).NotTo(HaveKey(CorrelationField))
		Expect(string(got["user"])).To(Equal(`"end-user-7"`))
		code, e := read(s, testKey, "owui-9")
		Expect(code).To(Equal(http.StatusOK))
		Expect(e.Correlation).To(Equal("owui-9"))
	})

	It("strips the correlation field even when diagnostics are off", func() {
		var got map[string]json.RawMessage
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(json.NewDecoder(r.Body).Decode(&got)).To(Succeed())
			sse(w, r)
		}))
		defer upstream.Close()
		s := newProxyServerWithBurst(upstream.URL, 600, 10)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true,"gpuaas_correlation_id":"owui-10"}`))
		Expect(rr.Code).To(Equal(http.StatusOK))
		Expect(got).NotTo(HaveKey(CorrelationField))
	})

	It("finds the newest finished request when a caller reuses its request id", func() {
		upstream := httptest.NewServer(http.HandlerFunc(sse))
		defer upstream.Close()
		s := newProxyServerWithBurst(upstream.URL, 600, 10)
		Expect(s.EnableDiagnostics(16)).To(Succeed())
		for _, c := range []string{"first", "second"} {
			r := authedRequest(`{"model":"` + testModel + `","stream":true,"gpuaas_correlation_id":"` + c + `"}`)
			r.Header.Set("X-Request-Id", "reused-id")
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, r)
			Expect(rr.Code).To(Equal(http.StatusOK))
		}
		code, e := read(s, testKey, "reused-id")
		Expect(code).To(Equal(http.StatusOK))
		Expect(e.Correlation).To(Equal("second"))
	})

	It("carries the request span's trace id when tracing is on, and none when it is off", func() {
		upstream := httptest.NewServer(http.HandlerFunc(sse))
		defer upstream.Close()
		s := newProxyServerWithBurst(upstream.URL, 600, 10)
		Expect(s.EnableDiagnostics(16)).To(Succeed())
		spans := tracetest.NewSpanRecorder()
		s.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true,"gpuaas_correlation_id":"traced"}`))
		Expect(rr.Code).To(Equal(http.StatusOK))
		_, e := read(s, testKey, "traced")
		var root string
		for _, sp := range spans.Ended() {
			if sp.Name() == spanRequest {
				root = sp.SpanContext().TraceID().String()
			}
		}
		Expect(root).NotTo(BeEmpty())
		Expect(e.TraceID).To(Equal(root))

		s.TracerProvider = noop.NewTracerProvider()
		rr = httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true,"gpuaas_correlation_id":"untraced"}`))
		_, e = read(s, testKey, "untraced")
		Expect(e.TraceID).To(BeEmpty())
	})

	It("returns the newer entry when an id is one request's correlation and a later request's id", func() {
		d := &diagnosticsRing{size: 4, byID: map[string]int{}, byCorr: map[string]int{}}
		d.add(DiagnosticsEntry{RequestID: "r1", Tenant: "t", Correlation: "x"})
		d.add(DiagnosticsEntry{RequestID: "x", Tenant: "t"})
		e, ok := d.lookup("t", "x")
		Expect(ok).To(BeTrue())
		Expect(e.RequestID).To(Equal("x"))
		d.add(DiagnosticsEntry{RequestID: "r3", Tenant: "t", Correlation: "x"})
		e, _ = d.lookup("t", "x")
		Expect(e.RequestID).To(Equal("r3"))
	})

	It("forgets the oldest entry once the ring is full", func() {
		d := &diagnosticsRing{size: 2, byID: map[string]int{}, byCorr: map[string]int{}}
		d.add(DiagnosticsEntry{RequestID: "a", Tenant: "t", Correlation: "ca"})
		d.add(DiagnosticsEntry{RequestID: "b", Tenant: "t"})
		d.add(DiagnosticsEntry{RequestID: "c", Tenant: "t"})
		_, ok := d.lookup("t", "a")
		Expect(ok).To(BeFalse())
		_, ok = d.lookup("t", "ca")
		Expect(ok).To(BeFalse())
		_, ok = d.lookup("t", "c")
		Expect(ok).To(BeTrue())
		Expect(d.byID).To(HaveLen(2))
	})
})
