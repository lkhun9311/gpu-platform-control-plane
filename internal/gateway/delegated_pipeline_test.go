package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/textproto"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// The header names are written out, so these specs compile on a tree without the feature and fail there on who served.
const (
	hdrSelection = "X-Endpoint-Selection"
	hdrPicked    = "X-Endpoint-Picked"
	hdrServed    = "X-Endpoint-Served"
	hdrPickID    = "X-Endpoint-Pick-Id"
	hdrDest      = "X-Gateway-Destination-Endpoint"
)

// pickAsk is one question a picker was asked.
type pickAsk struct {
	headers map[string]string
	body    string
}

// pickEnd is how the stream of an answered question ended, as the picker saw it.
type pickEnd struct {
	status string
	ended  bool
}

// fakePicker speaks ext-proc as llm-d's v1.1.0 picker does: over TLS with a certificate it signed itself, and answering only once the whole body has arrived.
type fakePicker struct {
	extprocv3.UnimplementedExternalProcessorServer
	addr string
	srv  *grpc.Server
	// decide answers the n-th question, from 1.
	decide func(ctx context.Context, n int, ask pickAsk) *extprocv3.ProcessingResponse

	mu   sync.Mutex
	asks []pickAsk
	ends []pickEnd
}

func (p *fakePicker) Process(stream extprocv3.ExternalProcessor_ProcessServer) error {
	ask := pickAsk{headers: map[string]string{}}
	for {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		for _, h := range req.GetRequestHeaders().GetHeaders().GetHeaders() {
			ask.headers[strings.ToLower(h.GetKey())] = h.GetValue() + string(h.GetRawValue())
		}
		ask.body += string(req.GetRequestBody().GetBody())
		if req.GetRequestBody().GetEndOfStream() {
			break
		}
	}
	p.mu.Lock()
	p.asks = append(p.asks, ask)
	n := len(p.asks)
	p.mu.Unlock()
	resp := p.decide(stream.Context(), n, ask)
	if resp == nil {
		<-stream.Context().Done()
		return stream.Context().Err()
	}
	if err := stream.Send(resp); err != nil || resp.GetImmediateResponse() != nil {
		return err
	}
	// The real picker sends the body back in pieces, which a client that stopped reading would leave stuck.
	for range 3 {
		if err := stream.Send(&extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestBody{RequestBody: &extprocv3.BodyResponse{}}}); err != nil {
			return err
		}
	}
	var end pickEnd
	for {
		req, err := stream.Recv()
		if err != nil {
			break
		}
		for _, h := range req.GetResponseHeaders().GetHeaders().GetHeaders() {
			if h.GetKey() == ":status" {
				end.status = h.GetValue() + string(h.GetRawValue())
			}
		}
		end.ended = end.ended || req.GetResponseBody().GetEndOfStream()
	}
	p.mu.Lock()
	p.ends = append(p.ends, end)
	p.mu.Unlock()
	return nil
}

func (p *fakePicker) asked() []pickAsk {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]pickAsk(nil), p.asks...)
}

func (p *fakePicker) ended() []pickEnd {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]pickEnd(nil), p.ends...)
}

// names answers with addr, in the raw value llm-d fills.
func names(addr string) *extprocv3.ProcessingResponse {
	return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestHeaders{RequestHeaders: &extprocv3.HeadersResponse{
		Response: &extprocv3.CommonResponse{HeaderMutation: &extprocv3.HeaderMutation{SetHeaders: []*corev3.HeaderValueOption{
			{Header: &corev3.HeaderValue{Key: "x-something-else", RawValue: []byte("ignored")}},
			{Header: &corev3.HeaderValue{Key: "x-gateway-destination-endpoint", RawValue: []byte(addr)}},
		}}}}}}
}

// sheds answers without a pick, as llm-d does for a request it will not place.
func sheds(code typev3.StatusCode, reason string) *extprocv3.ProcessingResponse {
	im := &extprocv3.ImmediateResponse{Status: &typev3.HttpStatus{Code: code}, Body: []byte("secret detail")}
	if reason != "" {
		im.Headers = &extprocv3.HeaderMutation{SetHeaders: []*corev3.HeaderValueOption{
			{Header: &corev3.HeaderValue{Key: "x-llm-d-request-dropped-reason", RawValue: []byte(reason)}}}}
	}
	return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ImmediateResponse{ImmediateResponse: im}}
}

func selfSigned() tls.Certificate {
	GinkgoHelper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func startPicker(decide func(ctx context.Context, n int, ask pickAsk) *extprocv3.ProcessingResponse) *fakePicker {
	GinkgoHelper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	p := &fakePicker{addr: lis.Addr().String(), decide: decide,
		// Stop then waits for the answers under way, which read variables that the next spec writes.
		srv: grpc.NewServer(grpc.WaitForHandlers(true),
			grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{selfSigned()}, NextProtos: []string{"h2"}})))}
	extprocv3.RegisterExternalProcessorServer(p.srv, p)
	go func() { _ = p.srv.Serve(lis) }()
	DeferCleanup(p.srv.Stop)
	return p
}

// engineHit is one request an engine received.
type engineHit struct {
	dest []string
	auth string
	body string
}

type fakeEngine struct {
	name, addr string
	mu         sync.Mutex
	got        []engineHit
	// answer replaces the default body when set.
	answer http.HandlerFunc
}

func (e *fakeEngine) hits() []engineHit {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]engineHit(nil), e.got...)
}

func startEngine(name string) *fakeEngine {
	e := &fakeEngine{name: name}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.got = append(e.got, engineHit{dest: r.Header.Values(hdrDest), auth: r.Header.Get("Authorization"), body: string(body)})
		e.mu.Unlock()
		if e.answer != nil {
			e.answer(w, r)
			return
		}
		_, _ = io.WriteString(w, name)
	}))
	DeferCleanup(srv.Close)
	e.addr = strings.TrimPrefix(srv.URL, "http://")
	return e
}

// sliceFor is the EndpointSlice Kubernetes would keep for one Pod behind a Service.
func sliceFor(ns, service, pod, addr string, ready bool) *discoveryv1.EndpointSlice {
	GinkgoHelper()
	host, port, err := net.SplitHostPort(addr)
	Expect(err).NotTo(HaveOccurred())
	n, err := strconv.Atoi(port)
	Expect(err).NotTo(HaveOccurred())
	return &discoveryv1.EndpointSlice{
		Namespace: ns, Name: service + "-" + pod, Labels: map[string]string{discoveryv1.LabelServiceName: service},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{host}, Conditions: discoveryv1.EndpointConditions{Ready: new(ready)},
			TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: ns, Name: pod, UID: types.UID("uid-" + pod)}}},
		Ports: []discoveryv1.EndpointPort{{Port: new(int32(n))}},
	}
}

// pickerServiceUID is the picker Service the operator recorded for the deployment under test.
const pickerServiceUID = "uid-chat-epp"

// engineServiceUID is the serving Service recorded for it.
const engineServiceUID = "uid-chat"

// ownedSlice is a slice the endpointslice controller made for the Service with that UID.
func ownedSlice(s *discoveryv1.EndpointSlice, service types.UID) *discoveryv1.EndpointSlice {
	s.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: s.Labels[discoveryv1.LabelServiceName], UID: service, Controller: new(true)}}
	return s
}

func pickerSlice(pod, addr string, service types.UID) *discoveryv1.EndpointSlice {
	return ownedSlice(sliceFor(testTenantNS, "chat-epp", pod, addr, true), service)
}

func engineSlice(pod, addr string, ready bool) *discoveryv1.EndpointSlice {
	return ownedSlice(sliceFor(testTenantNS, "chat", pod, addr, ready), engineServiceUID)
}

var _ = Describe("delegated traffic", func() {
	const name = "chat"
	ctx := context.Background()
	var a, b, service *fakeEngine
	var infd *platformv1.InferenceDeployment
	var s *Server

	BeforeEach(func() {
		a, b, service = startEngine("engine-a"), startEngine("engine-b"), startEngine("the-service")
		infd = newInfD(name, testTenantNS, testModel, 8090, time.Now())
		infd.Spec.EndpointSelection = platformv1.EndpointSelectionDelegated
		infd.Status.EndpointSelection = platformv1.EndpointSelectionDelegated
		infd.Status.EndpointPickerServiceUID, infd.Status.EngineServiceUID = pickerServiceUID, engineServiceUID
	})
	// start builds a gateway whose cluster holds infd, the two engines behind it and, when given, the picker.
	start := func(p *fakePicker, extra ...client.Object) {
		GinkgoHelper()
		s = newAdmissionServer("", tierStandard, AdmissionOff, nil)
		objs := []client.Object{
			&corev1.Secret{Name: testSecret, Namespace: testGatewayNS, Data: map[string][]byte{testKey: []byte(testTenant)}},
			&platformv1.GPUQuotaPolicy{Name: "p", Spec: platformv1.GPUQuotaPolicySpec{Tenant: testTenant, TargetNamespace: testTenantNS,
				RateLimit: &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 60000, Burst: 1000}}},
			infd, engineSlice("chat-a", a.addr, true), engineSlice("chat-b", b.addr, true),
		}
		if p != nil {
			objs = append(objs, pickerSlice("chat-epp-0", p.addr, pickerServiceUID))
		}
		s.Client = newRouterClient(append(objs, extra...)...)
		// Every Service name of the cluster leads to one server, so a request that went around the picker is seen and not lost to DNS.
		s.transportOnce.Do(func() {
			t := newTransport(0)
			d := &net.Dialer{}
			t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if strings.Contains(addr, ".svc:") {
					addr = service.addr
				}
				return d.DialContext(ctx, network, addr)
			}
			s.transport = t
		})
	}
	body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hello"}],"max_tokens":3}`
	send := func(edit ...func(*http.Request)) *httptest.ResponseRecorder {
		r := authedRequest(body)
		for _, e := range edit {
			e(r)
		}
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		return rr
	}
	always := func(addr string) func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse {
		return func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse { return names(addr) }
	}
	errorCodeOf := func(rr *httptest.ResponseRecorder) string {
		GinkgoHelper()
		var e errorBody
		Expect(json.Unmarshal(rr.Body.Bytes(), &e)).To(Succeed(), rr.Body.String())
		return e.Error.Code
	}
	nobodyServed := func() {
		GinkgoHelper()
		Expect(service.hits()).To(BeEmpty(), "the request went to the Service, a choice the picker did not make")
		Expect(a.hits()).To(BeEmpty())
		Expect(b.hits()).To(BeEmpty())
	}

	// Mutation named in #970: send a delegated deployment's requests to its Service.
	It("sends every request to the Pod the picker names, and says so", func() {
		p := startPicker(always(b.addr))
		start(p)
		ids := map[string]bool{}
		for range 10 {
			rr := send()
			Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
			Expect(rr.Body.String()).To(Equal("engine-b"))
			Expect(rr.Header().Get(hdrSelection)).To(Equal("Delegated"))
			Expect(rr.Header().Get(hdrPicked)).To(Equal("chat-b"))
			Expect(rr.Header().Get(hdrServed)).To(Equal("chat-b"))
			ids[rr.Header().Get(hdrPickID)] = true
		}
		Expect(ids).To(HaveLen(10), "one pick ID names one question")
		Expect(b.hits()).To(HaveLen(10))
		for _, h := range b.hits() {
			Expect(h.dest).To(Equal([]string{b.addr}))
		}
		for _, q := range p.asked() {
			Expect(ids).To(HaveKey(q.headers["x-request-id"]), "the picker's log joins to the response by this ID")
		}
		Expect(a.hits()).To(BeEmpty())
		Expect(service.hits()).To(BeEmpty())
	})

	It("tells the picker what is asked and nothing a caller could steer it with", func() {
		p := startPicker(always(a.addr))
		start(p)
		rr := send(func(r *http.Request) {
			r.Header.Set("X-Llm-D-Pin-Host-Port", b.addr)
			r.Header.Set("X-Gateway-Destination-Endpoint-Subset", b.addr)
			r.Header.Set(hdrDest, b.addr)
		})
		Expect(rr.Code).To(Equal(http.StatusOK))
		asks := p.asked()
		Expect(asks).To(HaveLen(1))
		Expect(asks[0].body).To(MatchJSON(body))
		Expect(asks[0].headers).To(HaveKeyWithValue(":path", "/v1/chat/completions"))
		Expect(asks[0].headers).To(HaveKeyWithValue(":method", "POST"))
		for k := range asks[0].headers {
			Expect([]string{":method", ":path", "content-type", "x-request-id"}).To(ContainElement(k))
		}
		Expect(a.hits()).To(HaveLen(1))
		Expect(a.hits()[0].auth).To(BeEmpty())
		Expect(a.hits()[0].body).To(MatchJSON(body), "the picker answers where, never what")
	})

	It("refuses when the picker is gone, naming it, and neither the Service nor another deployment serves", func() {
		spare := newInfD("spare", testTenantNS, testModel, 8090, time.Now().Add(time.Hour))
		start(nil, spare)
		began := time.Now()
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable), rr.Body.String())
		Expect(errorCodeOf(rr)).To(Equal("endpoint_picker_unavailable"))
		Expect(rr.Body.String()).To(ContainSubstring("chat-epp"))
		Expect(rr.Header().Get(hdrServed)).To(BeEmpty())
		Expect(time.Since(began)).To(BeNumerically("<", 4*time.Second))
		nobodyServed()
	})

	It("refuses when the picker's address refuses connections", func() {
		p := startPicker(always(a.addr))
		p.srv.Stop()
		start(p)
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable), rr.Body.String())
		Expect(errorCodeOf(rr)).To(Equal("endpoint_picker_unavailable"))
		nobodyServed()
	})

	It("waits out a picker that comes back within the budget", func() {
		p := startPicker(always(a.addr))
		start(nil)
		time.AfterFunc(400*time.Millisecond, func() {
			defer GinkgoRecover()
			Expect(s.Client.Create(ctx, pickerSlice("chat-epp-0", p.addr, pickerServiceUID))).To(Succeed())
		})
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
		Expect(rr.Body.String()).To(Equal("engine-a"))
	})

	DescribeTable("asks the other picker when the one it prefers is still listed and gives no usable answer", func(answer *extprocv3.ProcessingResponse, fail func(*fakePicker)) {
		// The gateway prefers the lower address, so that one is made to fail; the other way round no request would notice.
		bad, good := startPicker(nil), startPicker(nil)
		if netip.MustParseAddrPort(good.addr).Compare(netip.MustParseAddrPort(bad.addr)) < 0 {
			bad, good = good, bad
		}
		good.decide = always(a.addr)
		bad.decide = func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse { return answer }
		fail(bad)
		start(bad, pickerSlice("chat-epp-1", good.addr, pickerServiceUID))
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
		Expect(rr.Body.String()).To(Equal("engine-a"))
	},
		Entry("it refuses connections", nil, func(p *fakePicker) { p.srv.Stop() }),
		Entry("it takes the question and stays silent", nil, func(*fakePicker) {}),
		Entry("it names an engine that is long gone", names("192.0.2.9:8090"), func(*fakePicker) {}),
		Entry("it names nothing", names(""), func(*fakePicker) {}),
	)

	It("does not enter a delegated deployment as another's fallback", func() {
		head := newInfD("plain", testTenantNS, testModel, 8090, time.Now().Add(-time.Hour))
		p := startPicker(always(a.addr))
		start(p, head)
		// The head's Service leads nowhere; the delegated one's leads to the shared server.
		s.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			switch {
			case strings.HasPrefix(addr, "plain."):
				return nil, &net.OpError{Op: "dial", Err: fmt.Errorf("refused")}
			case strings.Contains(addr, ".svc:"):
				addr = service.addr
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusBadGateway), rr.Body.String())
		nobodyServed()
	})

	It("does not enter a fallback that became delegated while the head was being dialled", func() {
		infd.Status.EndpointSelection = ""
		start(startPicker(always(a.addr)), newInfD("plain", testTenantNS, testModel, 8090, time.Now().Add(-time.Hour)))
		s.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !strings.HasPrefix(addr, "plain.") {
				return (&net.Dialer{}).DialContext(ctx, network, service.addr)
			}
			got := &platformv1.InferenceDeployment{}
			if err := s.Client.Get(ctx, client.ObjectKeyFromObject(infd), got); err != nil {
				return nil, err
			}
			got.Status.EndpointSelection = platformv1.EndpointSelectionDelegated
			if err := s.Client.Update(ctx, got); err != nil {
				return nil, err
			}
			return nil, &net.OpError{Op: "dial", Err: fmt.Errorf("refused")}
		}
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable), rr.Body.String())
		nobodyServed()
	})

	Describe("a pick that is not a ready endpoint of this deployment", func() {
		It("is not dialled when it is another tenant's engine", func() {
			theirs := startEngine("another-tenant")
			p := startPicker(always(theirs.addr))
			start(p, sliceFor("another-tenant", name, "chat-theirs", theirs.addr, true))
			rr := send()
			Expect(rr.Code).To(Equal(http.StatusServiceUnavailable), rr.Body.String())
			Expect(errorCodeOf(rr)).To(Equal("endpoint_pick_invalid"))
			Expect(rr.Body.String()).NotTo(ContainSubstring(theirs.addr), "a refusal must not hand out Pod addresses")
			Expect(theirs.hits()).To(BeEmpty())
			nobodyServed()
		})

		It("is not dialled when it is another deployment's engine of the same tenant", func() {
			other := startEngine("other-deployment")
			p := startPicker(always(other.addr))
			start(p, sliceFor(testTenantNS, "other", "other-0", other.addr, true))
			Expect(errorCodeOf(send())).To(Equal("endpoint_pick_invalid"))
			Expect(other.hits()).To(BeEmpty())
		})

		// The replacement carries every label of the operator's Service and selects the neighbour's Pods.
		// Mutation that turns this red: ignore whose Service an engine's slice belongs to.
		It("is not dialled when another Service was made in the serving Service's place", func() {
			other := startEngine("other-deployment")
			p := startPicker(always(other.addr))
			start(p, ownedSlice(sliceFor(testTenantNS, name, "other-0", other.addr, true), "uid-of-the-replacement"))
			Expect(errorCodeOf(send())).To(Equal("endpoint_pick_invalid"))
			Expect(other.hits()).To(BeEmpty())
			nobodyServed()
		})

		It("is not dialled when the slice was made by hand, or no serving Service is recorded", func() {
			infd.Status.EngineServiceUID = ""
			other := startEngine("by-hand")
			p := startPicker(always(other.addr))
			start(p, sliceFor(testTenantNS, name, "by-hand", other.addr, true))
			Expect(errorCodeOf(send())).To(Equal("endpoint_pick_invalid"))
			Expect(other.hits()).To(BeEmpty())
		})

		It("is asked about again when the engine stopped being ready after the pick", func() {
			p := startPicker(func(_ context.Context, n int, _ pickAsk) *extprocv3.ProcessingResponse {
				if n > 1 {
					return names(b.addr)
				}
				defer GinkgoRecover()
				gone := engineSlice("chat-a", a.addr, false)
				stored := &discoveryv1.EndpointSlice{}
				Expect(s.Client.Get(ctx, client.ObjectKeyFromObject(gone), stored)).To(Succeed())
				stored.Endpoints = gone.Endpoints
				Expect(s.Client.Update(ctx, stored)).To(Succeed())
				return names(a.addr)
			})
			start(p)
			rr := send()
			Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
			Expect(rr.Body.String()).To(Equal("engine-b"))
			Expect(rr.Header().Get(hdrPicked)).To(Equal("chat-b"))
			Expect(a.hits()).To(BeEmpty())
			Expect(p.asked()).To(HaveLen(2))
		})

		DescribeTable("is refused when it is not exactly one address", func(answer func() string) {
			p := startPicker(always(answer()))
			start(p)
			Expect(errorCodeOf(send())).To(Equal("endpoint_pick_invalid"))
			nobodyServed()
		},
			Entry("two addresses", func() string { return a.addr + "," + b.addr }),
			Entry("a name", func() string { return "chat.vision.svc:8090" }),
			Entry("nothing", func() string { return "" }),
		)
	})

	It("refuses a picker that names two engines in two headers", func() {
		p := startPicker(func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse {
			resp := names(a.addr)
			m := resp.GetRequestHeaders().GetResponse().GetHeaderMutation()
			m.SetHeaders = append(m.SetHeaders, names(b.addr).GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders()...)
			return resp
		})
		start(p)
		Expect(errorCodeOf(send())).To(Equal("endpoint_pick_invalid"))
		nobodyServed()
	})

	// Mutation that turns this red: log the cause as the error, which the incident store keeps.
	It("logs a picker's own words only under a key the store drops", func() {
		p := startPicker(func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse {
			return sheds(typev3.StatusCode_TooManyRequests, "secret reason")
		})
		start(p)
		buf := &lineBuffer{}
		send(func(r *http.Request) {
			*r = *r.WithContext(log.IntoContext(r.Context(), zap.New(zap.WriteTo(buf), zap.JSONEncoder(), zap.UseDevMode(false))))
		})
		_, lines := buf.lines()
		said := 0
		for _, l := range lines {
			if l["msg"] == "no engine was chosen; refusing" {
				said++
				Expect(l).To(HaveKeyWithValue("picker_cause", And(ContainSubstring("secret detail"), ContainSubstring("secret reason"))))
			}
			delete(l, "picker_cause")
			Expect(fmt.Sprint(l)).NotTo(ContainSubstring("secret"))
		}
		Expect(said).To(Equal(1))
	})

	DescribeTable("a picker that answers without a pick", func(resp *extprocv3.ProcessingResponse, status int, code string, atOnce bool) {
		p := startPicker(func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse { return resp })
		start(p)
		rr := send()
		Expect(rr.Code).To(Equal(status), rr.Body.String())
		Expect(errorCodeOf(rr)).To(Equal(code))
		Expect(rr.Body.String()).To(ContainSubstring("chat-epp"))
		Expect(rr.Body.String()).NotTo(ContainSubstring("secret detail"))
		if atOnce {
			Expect(p.asked()).To(HaveLen(1))
		} else {
			Expect(len(p.asked())).To(BeNumerically(">", 1))
		}
		nobodyServed()
	},
		Entry("it sheds the request", sheds(typev3.StatusCode_TooManyRequests, "saturated"), http.StatusServiceUnavailable, "endpoint_picker_refused", true),
		Entry("it finds the request malformed", sheds(typev3.StatusCode_BadRequest, ""), http.StatusBadRequest, "endpoint_picker_rejected_request", true),
		Entry("it knows no engine", sheds(typev3.StatusCode_ServiceUnavailable, "rejected-no-endpoints"), http.StatusServiceUnavailable, "endpoint_picker_unavailable", false),
	)

	Describe("a picker that never answers", func() {
		silent := func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse { return nil }

		// afterwards runs change while the request is still waiting for the silent picker.
		afterwards := func(change func()) {
			done := make(chan struct{})
			DeferCleanup(func() { <-done })
			time.AfterFunc(700*time.Millisecond, func() {
				defer close(done)
				defer GinkgoRecover()
				change()
			})
		}

		// Mutation that turns these two red: wait for the only picker to the end of the budget.
		It("is left for one that becomes ready meanwhile", func() {
			start(startPicker(silent))
			good := startPicker(always(a.addr))
			afterwards(func() {
				Expect(s.Client.Create(ctx, pickerSlice("chat-epp-1", good.addr, pickerServiceUID))).To(Succeed())
			})
			rr := send()
			Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
			Expect(rr.Body.String()).To(Equal("engine-a"))
		})

		It("is left when the mode is turned off meanwhile", func() {
			start(startPicker(silent))
			afterwards(func() {
				got := &platformv1.InferenceDeployment{}
				Expect(s.Client.Get(ctx, client.ObjectKeyFromObject(infd), got)).To(Succeed())
				got.Spec.EndpointSelection = ""
				Expect(s.Client.Update(ctx, got)).To(Succeed())
			})
			Expect(send().Body.String()).To(Equal("the-service"))
		})

		// A pause here would outlast the budget, and the request would be refused with somewhere to go.
		// Mutation that turns this red: pause after leaving a picker as after any other failure.
		It("is left at once when the mode is turned off with less than one pause to go", func() {
			start(startPicker(silent))
			under, off := s.Client, sync.Once{}
			// Only the look that runs while the picker is waited for has the budget's deadline.
			s.Client = interceptor.NewClient(under.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if end, ok := ctx.Deadline(); ok {
						off.Do(func() {
							defer GinkgoRecover()
							time.Sleep(time.Until(end) - pickRetryDelay*4/5)
							got := &platformv1.InferenceDeployment{}
							Expect(under.Get(context.Background(), client.ObjectKeyFromObject(infd), got)).To(Succeed())
							got.Spec.EndpointSelection = ""
							Expect(under.Update(context.Background(), got)).To(Succeed())
						})
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			rr := send()
			Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
			Expect(rr.Body.String()).To(Equal("the-service"))
		})

		// slowLooks holds every look at the pickers of one namespace until the wait that asked for it ends.
		slowLooks := func(under client.Client, namespace string) client.Client {
			return interceptor.NewClient(under.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					o := (&client.ListOptions{}).ApplyOptions(opts)
					if _, ok := ctx.Deadline(); ok && o.Namespace == namespace {
						<-ctx.Done()
						return ctx.Err()
					}
					return c.List(ctx, list, opts...)
				},
			})
		}

		// Mutation that turns this red: look at the pickers before the mode.
		It("is left when the mode is turned off, however long a look at the pickers takes", func() {
			start(startPicker(silent))
			s.Client = slowLooks(s.Client, testTenantNS)
			got := &platformv1.InferenceDeployment{}
			time.AfterFunc(pickPatience/2, func() {
				defer GinkgoRecover()
				Expect(s.Client.Get(ctx, client.ObjectKeyFromObject(infd), got)).To(Succeed())
				got.Spec.EndpointSelection = ""
				Expect(s.Client.Update(ctx, got)).To(Succeed())
			})
			Expect(send().Body.String()).To(Equal("the-service"))
		})

		// Mutation that turns this red: hold one lock for the looks at every deployment's pickers.
		It("keeps nobody waiting who looks at another deployment's pickers", func() {
			start(startPicker(silent))
			s.Client = slowLooks(s.Client, "another")
			slow, end := context.WithTimeout(ctx, 5*time.Second)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = s.pickerLook.at(slow, s, "another", "chat-epp")
			}()
			DeferCleanup(func() { end(); <-done })
			time.Sleep(100 * time.Millisecond)
			began := time.Now()
			eps, err := s.pickerLook.at(ctx, s, testTenantNS, "chat-epp")
			Expect(err).NotTo(HaveOccurred())
			Expect(eps).To(HaveLen(1))
			Expect(time.Since(began)).To(BeNumerically("<", 2*time.Second))
		})

		// A look walks every EndpointSlice of the namespace, and a busy picker that stalls has many requests waiting.
		// Mutation that turns this red: have every waiting request look for itself.
		It("is watched once for all the requests that wait for it", func() {
			start(startPicker(silent))
			var looks atomic.Int64
			s.Client = interceptor.NewClient(s.Client.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					// Only the look that runs while the picker is waited for has the budget's deadline.
					if _, ok := ctx.Deadline(); ok {
						looks.Add(1)
					}
					return c.List(ctx, list, opts...)
				},
			})
			var wg sync.WaitGroup
			for range 20 {
				wg.Go(func() {
					defer GinkgoRecover()
					Expect(send().Code).To(Equal(http.StatusServiceUnavailable))
				})
			}
			wg.Wait()
			Expect(looks.Load()).To(And(BeNumerically(">", 0), BeNumerically("<=", int64(pickBudget/pickLookAge))))
		})

		// Mutation that turns this red: give the only picker no more time than one of two gets.
		It("is told from one that is slow, which is asked once and waited for", func() {
			p := startPicker(func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse {
				time.Sleep(1200 * time.Millisecond)
				return names(a.addr)
			})
			start(p)
			rr := send()
			Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
			Expect(rr.Body.String()).To(Equal("engine-a"))
			Expect(p.asked()).To(HaveLen(1))
		})

		It("holds no in-flight slot while it is waited for, and the wait ends", func() {
			p := startPicker(silent)
			start(p)
			_, err := s.InitInflightLimiter(InflightLimits{Default: 1, Tenants: map[string]int{}}, nil)
			Expect(err).NotTo(HaveOccurred())
			began := time.Now()
			var wg sync.WaitGroup
			codes := make([]int, 20)
			for i := range codes {
				wg.Go(func() { codes[i] = send().Code })
			}
			wg.Wait()
			for _, c := range codes {
				Expect(c).To(Equal(http.StatusServiceUnavailable), "a request took a slot it was not being served in, so its neighbour was refused with 429")
			}
			Expect(time.Since(began)).To(BeNumerically("<", 4*time.Second))
			nobodyServed()
		})

		It("gives an engine's admission turn back when the wait ends", func() {
			var calls atomic.Int32
			p := startPicker(func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse {
				if calls.Add(1) == 1 {
					return nil
				}
				return names(a.addr)
			})
			start(p)
			s.SetAdmitter(AdmissionSerialPrefill, newSerialPrefillAdmitter(20*time.Second))
			body = `{"model":"` + testModel + `","messages":[{"role":"user","content":"hello"}],"max_tokens":3,"stream":true}`
			Expect(send().Code).To(Equal(http.StatusServiceUnavailable))
			began := time.Now()
			Expect(send().Code).To(Equal(http.StatusOK))
			Expect(time.Since(began)).To(BeNumerically("<", time.Second), "the refused request still held the engine's turn")
		})

		It("is metered as refused and carries no usage", func() {
			p := startPicker(silent)
			start(p)
			store, err := usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
			Expect(err).NotTo(HaveOccurred())
			rec := usage.NewRecorder(store, 8, nil, nil)
			s.RecordUsage(&UsageLedger{Store: store, Recorder: rec})
			Expect(send().Code).To(Equal(http.StatusServiceUnavailable))
			rec.Close()
			rows, err := store.Hourly(ctx, time.Unix(0, 0), time.Now().Add(time.Hour))
			Expect(err).NotTo(HaveOccurred())
			Expect(store.Close()).To(Succeed())
			Expect(rows).To(HaveLen(1))
			Expect(rows[0].Refused).To(Equal(int64(1)))
			Expect(rows[0].Requests).To(Equal(int64(1)))
			Expect(rows[0].Failed + rows[0].Completed + rows[0].InputTokens + rows[0].OutputTokens + rows[0].Estimated).To(BeZero())
		})
	})

	Describe("the mode taking effect", func() {
		It("uses the Service until the first picker has been ready, and says it did", func() {
			infd.Status.EndpointSelection = ""
			p := startPicker(always(a.addr))
			start(p)
			rr := send()
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(Equal("the-service"))
			Expect(rr.Header().Get(hdrSelection)).To(Equal("Service"))
			Expect(rr.Header().Get(hdrPicked)).To(BeEmpty())
			Expect(p.asked()).To(BeEmpty())
		})

		It("adds nothing to a deployment that never asked for it", func() {
			infd.Spec.EndpointSelection, infd.Status.EndpointSelection = "", ""
			start(nil)
			rr := send()
			Expect(rr.Body.String()).To(Equal("the-service"))
			for _, h := range []string{hdrSelection, hdrPicked, hdrServed, hdrPickID} {
				Expect(rr.Header()).NotTo(HaveKey(h))
			}
		})

		It("sends no prompt to a picker someone else holds", func() {
			infd.Status.Conditions = []metav1.Condition{{Type: platformv1.ConditionDelegatedRoutingReady, Status: metav1.ConditionFalse,
				Reason: platformv1.ReasonDelegatedRoutingConflict, LastTransitionTime: metav1.Now()}}
			p := startPicker(always(a.addr))
			start(p)
			rr := send()
			Expect(rr.Code).To(Equal(http.StatusServiceUnavailable), rr.Body.String())
			Expect(errorCodeOf(rr)).To(Equal("endpoint_picker_unavailable"))
			Expect(p.asked()).To(BeEmpty())
			nobodyServed()
		})

		// Mutation that turns this red: ignore whose Service a slice belongs to.
		DescribeTable("sends no prompt to a picker behind another Service of the same name", func(recorded types.UID, slice func(addr string) *discoveryv1.EndpointSlice) {
			infd.Status.EndpointPickerServiceUID = recorded
			impostor := startPicker(always(a.addr))
			start(nil, slice(impostor.addr))
			rr := send()
			Expect(rr.Code).To(Equal(http.StatusServiceUnavailable), rr.Body.String())
			Expect(errorCodeOf(rr)).To(Equal("endpoint_picker_unavailable"))
			Expect(impostor.asked()).To(BeEmpty(), "the prompt was sent before anyone looked whose picker this is")
			nobodyServed()
		},
			Entry("one made in its place", types.UID(pickerServiceUID), func(addr string) *discoveryv1.EndpointSlice {
				return pickerSlice("impostor", addr, "uid-of-the-replacement")
			}),
			Entry("a slice made by hand, which no Service owns", types.UID(pickerServiceUID), func(addr string) *discoveryv1.EndpointSlice {
				return sliceFor(testTenantNS, name+"-epp", "impostor", addr, true)
			}),
			Entry("a slice that names the Service and not as its controller", types.UID(pickerServiceUID), func(addr string) *discoveryv1.EndpointSlice {
				s := pickerSlice("impostor", addr, pickerServiceUID)
				s.OwnerReferences[0].Controller = nil
				return s
			}),
			Entry("any, before the operator has recorded one", types.UID(""), func(addr string) *discoveryv1.EndpointSlice {
				return sliceFor(testTenantNS, name+"-epp", "impostor", addr, true)
			}),
		)

		It("asks the picker of a Service made again once the operator has recorded it", func() {
			p := startPicker(always(a.addr))
			start(nil, pickerSlice("chat-epp-0", p.addr, "uid-made-again"))
			recorded := make(chan struct{})
			// Waited for, so a gateway that asks too early fails this spec and not the next one.
			DeferCleanup(func() { <-recorded })
			time.AfterFunc(300*time.Millisecond, func() {
				defer close(recorded)
				defer GinkgoRecover()
				got := &platformv1.InferenceDeployment{}
				Expect(s.Client.Get(ctx, client.ObjectKeyFromObject(infd), got)).To(Succeed())
				Expect(p.asked()).To(BeEmpty())
				got.Status.EndpointPickerServiceUID = "uid-made-again"
				Expect(s.Client.Update(ctx, got)).To(Succeed())
			})
			Expect(send().Body.String()).To(Equal("engine-a"))
		})

		It("stops asking when the mode is turned off meanwhile", func() {
			start(nil)
			time.AfterFunc(300*time.Millisecond, func() {
				defer GinkgoRecover()
				got := &platformv1.InferenceDeployment{}
				Expect(s.Client.Get(ctx, client.ObjectKeyFromObject(infd), got)).To(Succeed())
				got.Spec.EndpointSelection = ""
				Expect(s.Client.Update(ctx, got)).To(Succeed())
			})
			rr := send()
			Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
			Expect(rr.Body.String()).To(Equal("the-service"))
		})

		It("asks for a request that was waiting in admission when the mode came on", func() {
			infd.Status.EndpointSelection = ""
			p := startPicker(always(a.addr))
			start(p)
			s.SetAdmitter(AdmissionOff, admitAfter(func() {
				got := &platformv1.InferenceDeployment{}
				Expect(s.Client.Get(ctx, client.ObjectKeyFromObject(infd), got)).To(Succeed())
				got.Status.EndpointSelection = platformv1.EndpointSelectionDelegated
				Expect(s.Client.Update(ctx, got)).To(Succeed())
			}))
			Expect(send().Body.String()).To(Equal("engine-a"))
			Expect(service.hits()).To(BeEmpty())
		})
	})

	// The pick is an engine of the deployment that was charged, and that deployment is no longer the one allowed.
	// Mutation that turns this red: put the next candidate in the first one's place.
	It("sends nothing when another deployment asks for mutual TLS while the picker answers", func() {
		p := startPicker(func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse {
			later := newInfD("later", testTenantNS, testModel, 8090, time.Now())
			later.Spec.EngineTransport = platformv1.EngineTransportMTLS
			_ = s.Client.Create(ctx, later)
			return names(a.addr)
		})
		start(p)
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable), rr.Body.String())
		Expect(errorCodeOf(rr)).To(Equal(codeGrantEnded))
		nobodyServed()
	})

	// The way to the picker takes time, and the deployment that was charged can change in it.
	// Mutation that turns this red: ask the grant only before the connection to the picker is looked for.
	It("sends no prompt to a picker when mutual TLS is asked for while it is being reached", func() {
		p := startPicker(always(a.addr))
		front, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(front.Close)
		behind := p.addr
		p.addr = front.Addr().String()
		start(p)
		go func() {
			for {
				in, err := front.Accept()
				if err != nil {
					return
				}
				later := newInfD("later", testTenantNS, testModel, 8090, time.Now())
				later.Spec.EngineTransport = platformv1.EngineTransportMTLS
				_ = s.Client.Create(ctx, later)
				out, err := net.Dial("tcp", behind)
				if err != nil {
					return
				}
				go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
				go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
			}
		}()
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable), rr.Body.String())
		Expect(errorCodeOf(rr)).To(Equal(codeGrantEnded))
		Consistently(p.asked, "200ms").Should(BeEmpty())
		nobodyServed()
	})

	// The picked address was confirmed behind one Service, and by the time the engine is reached the operator has recorded another.
	// Mutation that turns this red: leave the recorded Service out of the snapshot.
	It("sends nothing to a picked engine once its deployment's Service was made again while it was dialled", func() {
		start(startPicker(always(a.addr)))
		s.pickedOnce.Do(func() {
			t := newTransport(0)
			t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				edit(s, name, func(d *platformv1.InferenceDeployment) { d.Status.EngineServiceUID = "uid-made-again" })
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			}
			s.picked = t
		})
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable), rr.Body.String())
		Expect(errorCodeOf(rr)).To(Equal(codeGrantEnded))
		for _, h := range a.hits() {
			Expect(h.body).To(BeEmpty(), "the prompt went out")
		}
		Expect(service.hits()).To(BeEmpty())
	})

	// The operator records its Services while the first picker starts, and requests are served by the Service meanwhile.
	// Mutation that turns this red: put the recorded Services into the snapshot of a deployment whose picker is not in force.
	It("goes on by the Service while the operator prepares the first picker", func() {
		infd.Status.EndpointSelection, infd.Status.EndpointPickerServiceUID, infd.Status.EngineServiceUID = "", "", ""
		start(nil)
		s.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			edit(s, name, func(d *platformv1.InferenceDeployment) {
				d.Status.EndpointPickerServiceUID, d.Status.EngineServiceUID = pickerServiceUID, engineServiceUID
			})
			return (&net.Dialer{}).DialContext(ctx, network, service.addr)
		}
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
		Expect(rr.Body.String()).To(Equal("the-service"))
	})

	It("gives the in-flight slot back before it asks a second time", func() {
		slots := &countingSlots{}
		var heldWhileAsked atomic.Int32
		p := startPicker(func(_ context.Context, n int, _ pickAsk) *extprocv3.ProcessingResponse {
			heldWhileAsked.Add(slots.held.Load())
			if n == 1 {
				return names(a.addr)
			}
			return names(b.addr)
		})
		start(p)
		s.inflightLimits, s.inflight = InflightLimits{Default: 5}, slots
		// The first pick's engine goes while the slot is taken.
		slots.first = func() {
			stored := &discoveryv1.EndpointSlice{}
			gone := engineSlice("chat-a", a.addr, false)
			Expect(s.Client.Get(ctx, client.ObjectKeyFromObject(gone), stored)).To(Succeed())
			stored.Endpoints = gone.Endpoints
			Expect(s.Client.Update(ctx, stored)).To(Succeed())
		}
		rr := send()
		Expect(rr.Body.String()).To(Equal("engine-b"))
		Expect(p.asked()).To(HaveLen(2))
		Expect(heldWhileAsked.Load()).To(BeZero(), "a slot was held by a request no engine was serving")
		Expect(slots.held.Load()).To(BeZero())
	})

	Describe("the mode changing while the in-flight slot is waited for", func() {
		change := func(edit func(*platformv1.InferenceDeployment)) {
			s.inflightLimits = InflightLimits{Default: 5}
			s.inflight = slotAfter(func() {
				got := &platformv1.InferenceDeployment{}
				Expect(s.Client.Get(ctx, client.ObjectKeyFromObject(infd), got)).To(Succeed())
				edit(got)
				Expect(s.Client.Update(ctx, got)).To(Succeed())
			})
		}

		It("is followed when the mode comes on", func() {
			infd.Status.EndpointSelection = ""
			start(startPicker(always(a.addr)))
			change(func(d *platformv1.InferenceDeployment) {
				d.Status.EndpointSelection = platformv1.EndpointSelectionDelegated
			})
			rr := send()
			Expect(rr.Body.String()).To(Equal("engine-a"))
			Expect(rr.Header().Values(hdrSelection)).To(Equal([]string{"Delegated"}))
			Expect(service.hits()).To(BeEmpty())
		})

		It("is followed when the mode goes off", func() {
			start(startPicker(always(a.addr)))
			change(func(d *platformv1.InferenceDeployment) { d.Spec.EndpointSelection = "" })
			rr := send()
			Expect(rr.Body.String()).To(Equal("the-service"))
			Expect(rr.Header()).NotTo(HaveKey(hdrPicked))
		})
	})

	It("finishes a response whose picker died after answering", func() {
		p := startPicker(always(a.addr))
		half := make(chan struct{})
		a.answer = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "first ")
			w.(http.Flusher).Flush()
			<-half
			_, _ = io.WriteString(w, "second")
		}
		start(p)
		time.AfterFunc(300*time.Millisecond, func() { p.srv.Stop(); close(half) })
		rr := send()
		Expect(rr.Code).To(Equal(http.StatusOK))
		Expect(rr.Body.String()).To(Equal("first second"))
	})

	It("tells the picker how each request ended", func() {
		p := startPicker(always(a.addr))
		start(p)
		Expect(send().Code).To(Equal(http.StatusOK))
		Eventually(p.ended).Should(Equal([]pickEnd{{status: "200", ended: true}}))
		a.answer = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }
		Expect(send().Code).To(Equal(http.StatusInternalServerError))
		Eventually(p.ended).Should(Equal([]pickEnd{{status: "200", ended: true}, {status: "500", ended: true}}))
	})

	It("drops an engine's own claim to have been picked", func() {
		forge := func(w http.ResponseWriter, _ *http.Request) {
			for _, h := range []string{hdrSelection, hdrPicked, hdrServed, hdrPickID} {
				w.Header().Set(h, "forged")
			}
		}
		a.answer, service.answer = forge, forge
		p := startPicker(always(a.addr))
		start(p)
		Expect(send().Header().Values(hdrPicked)).To(Equal([]string{"chat-a"}))

		// The same claim in the two other places a response has headers: before the answer and after the body.
		for _, declared := range []bool{true, false} {
			a.answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(hdrServed, "forged")
				w.Header().Set("Link", "</kept>")
				w.WriteHeader(http.StatusEarlyHints)
				w.Header().Del(hdrServed)
				name := http.TrailerPrefix + hdrServed
				if declared {
					name = hdrServed
					w.Header().Set("Trailer", hdrServed+", X-Kept")
				}
				_, _ = io.WriteString(w, "body")
				w.Header().Set(name, "forged")
				if declared {
					w.Header().Set("X-Kept", "yes")
				}
			}
			gw := httptest.NewServer(s.Handler())
			early := http.Header{}
			req := authedRequest(body)
			out, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got1xxResponse: func(_ int, h textproto.MIMEHeader) error {
				early = http.Header(h).Clone()
				return nil
			}}), http.MethodPost, gw.URL+"/v1/chat/completions", req.Body)
			Expect(err).NotTo(HaveOccurred())
			out.Header = req.Header
			resp, err := http.DefaultClient.Do(out)
			Expect(err).NotTo(HaveOccurred())
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			gw.Close()
			Expect(early.Get("Link")).To(Equal("</kept>"), "the engine's own early hints still pass")
			Expect(early.Values(hdrServed)).NotTo(ContainElement("forged"))
			Expect(resp.Header.Values(hdrServed)).To(Equal([]string{"chat-a"}))
			Expect(resp.Trailer.Values(hdrServed)).To(BeEmpty())
			if declared {
				Expect(resp.Trailer.Get("X-Kept")).To(Equal("yes"), "the engine's other trailers still pass")
			}
		}
		a.answer = forge
		infd.Spec.EndpointSelection, infd.Status.EndpointSelection = "", ""
		infd.ResourceVersion = ""
		start(nil)
		Expect(send().Header()).NotTo(HaveKey(hdrPicked))
	})
})

// admitAfter admits everything, once it has run what happens meanwhile.
type admitAfter func()

func (f admitAfter) Admit(context.Context, RequestMeta, *BackendRef, string, string) (bool, string) {
	f()
	return true, ""
}

// slotAfter is an in-flight store that always has room, once it has run what happens while it is asked.
type slotAfter func()

func (f slotAfter) Acquire(context.Context, string, int) (InflightLease, inflightOutcome, time.Duration, error) {
	f()
	return noLease{}, inflightAdmitted, 0, nil
}

// countingSlots is an in-flight store that always has room and counts the slots held.
type countingSlots struct {
	held  atomic.Int32
	once  sync.Once
	first func()
}

func (c *countingSlots) Acquire(context.Context, string, int) (InflightLease, inflightOutcome, time.Duration, error) {
	c.once.Do(c.first)
	c.held.Add(1)
	return &countedSlot{c: c}, inflightAdmitted, 0, nil
}

type countedSlot struct {
	c    *countingSlots
	once sync.Once
}

func (l *countedSlot) Release()              { l.once.Do(func() { l.c.held.Add(-1) }) }
func (l *countedSlot) Lost() <-chan struct{} { return nil }
