package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The diagnostics route lets a chat front end that holds only a tenant key read back what the gateway did with one request.
// What must hold: the entry carries the gateway's own first-content stamp, it is found by the body's user field, and no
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
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true,"user":"owui-1"}`))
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
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true,"user":"owui-2"}`))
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
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","stream":true,"user":"owui-3"}`))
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
