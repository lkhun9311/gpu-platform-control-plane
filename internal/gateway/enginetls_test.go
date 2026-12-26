package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls/enginetlstest"
)

// edit changes a deployment in the cluster s reads.
func edit(s *Server, name string, change func(*platformv1.InferenceDeployment)) {
	GinkgoHelper()
	var d platformv1.InferenceDeployment
	Expect(s.Client.Get(context.Background(), client.ObjectKey{Namespace: testTenantNS, Name: name}, &d)).To(Succeed())
	change(&d)
	Expect(s.Client.Update(context.Background(), &d)).To(Succeed())
}

// behindEngineTLS puts the real proxy, with the certificate in dir, in front of engine and returns its address.
func behindEngineTLS(dir string, engine *fakeEngine) string {
	GinkgoHelper()
	l, err := enginetls.Open(dir)
	Expect(err).NotTo(HaveOccurred())
	p := enginetls.NewProxy(l, &url.URL{Scheme: "http", Host: engine.addr})
	p.ErrorLog = log.New(GinkgoWriter, "", 0)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = p.Serve(ctx, ln, time.Second) }()
	DeferCleanup(func() { cancel(); <-done })
	return ln.Addr().String()
}

// thenStatic and thenSerial are the real admitters, with something happening once a request has been charged.
type thenStatic struct {
	*staticCapAdmitter
	then func()
}

func (a thenStatic) Admit(ctx context.Context, m RequestMeta, b *BackendRef, tenant, tier string) (bool, string) {
	defer a.then()
	return a.staticCapAdmitter.Admit(ctx, m, b, tenant, tier)
}

type thenSerial struct {
	*serialPrefillAdmitter
	then func()
}

func (a thenSerial) Reserve(ctx context.Context, m RequestMeta, b *BackendRef, tenant, tier string) (*reservation, bool, string) {
	defer a.then()
	return a.serialPrefillAdmitter.Reserve(ctx, m, b, tenant, tier)
}

// The whole request path against the real proxy, over real handshakes.
// A cluster's DNS is played by a table from Service names to listeners, for both of the gateway's transports.
var _ = Describe("an engine behind mutual TLS", func() {
	const body = `{"model":"` + testModel + `","messages":[{"role":"user","content":"hello"}],"max_tokens":3}`
	var ca *enginetlstest.CA
	var hosts map[string]string
	BeforeEach(func() {
		ca, hosts = enginetlstest.NewCA(GinkgoTB()), map[string]string{}
	})
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		return (&net.Dialer{}).DialContext(ctx, network, hosts[host])
	}
	host := func(name string) string { return name + "." + testTenantNS + ".svc" }
	proxied := func(leaf enginetlstest.Leaf, engine *fakeEngine) string {
		GinkgoHelper()
		return behindEngineTLS(ca.Dir(leaf), engine)
	}
	deployment := func(name string, age time.Duration, transport string) *platformv1.InferenceDeployment {
		d := newInfD(name, testTenantNS, testModel, 8080, time.Now().Add(-age))
		d.Spec.EngineTransport = transport
		return d
	}
	// gateway is a server whose cluster holds ds, with the client certificate in dir, or none for "".
	gateway := func(dir string, ds ...client.Object) *Server {
		GinkgoHelper()
		s := newAdmissionServer("", tierStandard, AdmissionOff, nil)
		s.Client = newRouterClient(append(ds,
			&corev1.Secret{Name: testSecret, Namespace: testGatewayNS, Data: map[string][]byte{testKey: []byte(testTenant)}},
			&platformv1.GPUQuotaPolicy{Name: "p", Spec: platformv1.GPUQuotaPolicySpec{Tenant: testTenant, TargetNamespace: testTenantNS,
				RateLimit: &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 60000, Burst: 1000}}})...)
		plain := newTransport(0)
		plain.DialContext = dial
		s.transportOnce.Do(func() { s.transport = plain })
		if dir != "" {
			l, err := enginetls.Open(dir)
			Expect(err).NotTo(HaveOccurred())
			s.UseEngineTLS(enginetls.NewTransport(l, plain))
		}
		return s
	}
	send := func(s *Server) (int, string) {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(body))
		return rr.Code, rr.Body.String()
	}
	codeOf := func(body string) string {
		GinkgoHelper()
		var e errorBody
		Expect(json.Unmarshal([]byte(body), &e)).To(Succeed(), body)
		return e.Error.Code
	}

	// Mutation that turns this red: build every backend's URL with http.
	It("is served through its proxy, and a deployment without it in the clear as before", func() {
		engine := startEngine("behind-the-proxy")
		hosts[host("chat")] = proxied(enginetlstest.Engine("chat", testTenantNS), engine)
		s := gateway(ca.Dir(enginetlstest.Gateway()), deployment("chat", 0, platformv1.EngineTransportMTLS))
		code, got := send(s)
		Expect(code).To(Equal(http.StatusOK), got)
		Expect(got).To(Equal("behind-the-proxy"))
		Expect(engine.hits()).To(HaveLen(1))
		Expect(engine.hits()[0].auth).To(BeEmpty())

		hosts[host("chat")] = engine.addr
		code, got = send(gateway("", deployment("chat", 0, "")))
		Expect(code).To(Equal(http.StatusOK), got)
	})

	// The status outlives the spec, because the engines that expect TLS outlive it as well.
	// Mutations that turn this red: read the spec alone, or the status alone.
	DescribeTable("is reached over TLS while either the spec or the status says so", func(spec, status, want string) {
		d := deployment("chat", 0, spec)
		d.Status.EngineTransport = status
		s := gateway("", d)
		refs, err := s.backendsFor(context.Background(), &platformv1.GPUQuotaPolicy{Spec: platformv1.GPUQuotaPolicySpec{TargetNamespace: testTenantNS}}, testModel)
		Expect(err).NotTo(HaveOccurred())
		Expect(refs[0].URL.Scheme).To(Equal(want))
	},
		Entry("asked for and not in force yet", platformv1.EngineTransportMTLS, platformv1.EngineTransportHTTP, schemeTLS),
		Entry("in force", platformv1.EngineTransportMTLS, platformv1.EngineTransportMTLS, schemeTLS),
		Entry("turned off and still in force", platformv1.EngineTransportHTTP, platformv1.EngineTransportMTLS, schemeTLS),
		Entry("off", platformv1.EngineTransportHTTP, platformv1.EngineTransportHTTP, schemePlain),
		Entry("never named", "", "", schemePlain),
	)

	// Every engine here would answer a plain request, so a gateway that fell back to one would be seen.
	// Mutations that turn this red: send an https request on the plain transport when there is no certificate, use an expired one, and leave the TLS code out of the answer.
	DescribeTable("refuses by name and never in the clear", func(dir func() string, leaf enginetlstest.Leaf, behindTLS bool, status int, code string) {
		engine := startEngine("engine")
		hosts[host("chat")] = engine.addr
		if behindTLS {
			hosts[host("chat")] = proxied(leaf, engine)
		}
		got, answer := send(gateway(dir(), deployment("chat", 0, platformv1.EngineTransportMTLS)))
		Expect(got).To(Equal(status), answer)
		Expect(codeOf(answer)).To(Equal(code))
		Expect(engine.hits()).To(BeEmpty())
	},
		Entry("a gateway without a certificate", func() string { return "" }, enginetlstest.Engine("chat", testTenantNS), true,
			http.StatusServiceUnavailable, enginetls.CodeNotConfigured),
		Entry("a gateway whose certificate has expired", func() string {
			g := enginetlstest.Gateway()
			g.Expired = true
			return ca.Dir(g)
		}, enginetlstest.Engine("chat", testTenantNS), true, http.StatusServiceUnavailable, enginetls.CodeCertificateExpired),
		Entry("an engine still without TLS", func() string { return ca.Dir(enginetlstest.Gateway()) }, enginetlstest.Leaf{}, false,
			http.StatusBadGateway, enginetls.CodeHandshakeFailed),
		Entry("another tenant's engine", func() string { return ca.Dir(enginetlstest.Gateway()) }, enginetlstest.Engine("chat", "nlp"), true,
			http.StatusBadGateway, enginetls.CodeHandshakeFailed),
	)

	// Whoever can make the first deployment unreachable could otherwise have the prompt sent in the clear to the second.
	// Mutation that turns this red: keep the plain ones among the candidates of a model that asks for TLS.
	It("falls back to another encrypted deployment and not to a plain one", func() {
		gone, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		hosts[host("first")] = gone.Addr().String()
		Expect(gone.Close()).To(Succeed())
		spare := startEngine("spare")
		hosts[host("second")] = spare.addr
		dir := ca.Dir(enginetlstest.Gateway())
		first := func() *platformv1.InferenceDeployment {
			return deployment("first", time.Hour, platformv1.EngineTransportMTLS)
		}

		code, got := send(gateway(dir, first(), deployment("second", 0, "")))
		Expect(code).To(Equal(http.StatusBadGateway), got)
		Expect(spare.hits()).To(BeEmpty())

		hosts[host("second")] = proxied(enginetlstest.Engine("second", testTenantNS), spare)
		code, got = send(gateway(dir, first(), deployment("second", 0, platformv1.EngineTransportMTLS)))
		Expect(code).To(Equal(http.StatusOK), got)
		Expect(got).To(Equal("spare"))
	})

	// A request can wait in admission, or for a head that does not answer, while somebody turns TLS on.
	// Mutations that turn this red: keep the address a request was admitted with, and enter a fallback without looking again.
	It("sends nothing in the clear once TLS was asked for while the request waited", func() {
		head, spare := startEngine("head"), startEngine("spare")
		hosts[host("first")], hosts[host("second")] = head.addr, spare.addr
		s := gateway("", deployment("first", time.Hour, ""), deployment("second", 0, ""))
		turnOn := func(name string) {
			GinkgoHelper()
			edit(s, name, func(d *platformv1.InferenceDeployment) { d.Spec.EngineTransport = platformv1.EngineTransportMTLS })
		}
		s.SetAdmitter(AdmissionSerialPrefill, admitAfter(func() { turnOn("first") }))
		code, got := send(s)
		Expect(code).To(Equal(http.StatusServiceUnavailable), got)
		Expect(codeOf(got)).To(Equal(codeGrantEnded))
		Expect(head.hits()).To(BeEmpty())
		Expect(spare.hits()).To(BeEmpty())

		// The head is plain here and gone, and the fallback turns to TLS while the head is dialled.
		s = gateway("", deployment("first", time.Hour, ""), deployment("second", 0, ""))
		s.transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "first.") {
				turnOn("second")
				return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
			}
			return dial(ctx, network, addr)
		}
		code, got = send(s)
		Expect(code).To(Equal(http.StatusServiceUnavailable), got)
		Expect(codeOf(got)).To(Equal(codeGrantEnded))
		Expect(spare.hits()).To(BeEmpty())
	})

	// Every plain deployment here would answer, and the one that asks for TLS cannot be a candidate or does not come first.
	// Mutations that turn this red: judge the candidates that are left, judge the head alone, and look only when the request is routed.
	DescribeTable("answers for the whole model once one deployment of it asks for TLS", func(change func(tls, plain *platformv1.InferenceDeployment)) {
		plain := startEngine("plain")
		hosts[host("plain")] = plain.addr
		a, b := deployment("tls", time.Hour, platformv1.EngineTransportMTLS), deployment("plain", 0, "")
		change(a, b)
		refused := func(s *Server, why string) {
			GinkgoHelper()
			code, got := send(s)
			Expect(code).To(Equal(http.StatusServiceUnavailable), got)
			Expect(codeOf(got)).To(Equal(why))
			Expect(plain.hits()).To(BeEmpty())
		}
		routed := gateway(ca.Dir(enginetlstest.Gateway()), a, b)
		refused(routed, enginetls.CodeRequired)
		// Already here, so such a request takes no turn in admission.
		_, err := routed.backendsFor(context.Background(), &platformv1.GPUQuotaPolicy{Spec: platformv1.GPUQuotaPolicySpec{TargetNamespace: testTenantNS}}, testModel)
		Expect(err).To(MatchError(errTLSRequired))

		// The same, when the one that asks appears while the request waits.
		a.ResourceVersion, b.ResourceVersion = "", ""
		s := gateway(ca.Dir(enginetlstest.Gateway()), b.DeepCopy())
		s.SetAdmitter(AdmissionSerialPrefill, admitAfter(func() {
			Expect(s.Client.Create(context.Background(), a.DeepCopy())).To(Succeed())
		}))
		refused(s, codeGrantEnded)

		// Another tenant's or another model's says nothing about this one.
		other := deployment("other", time.Hour, platformv1.EngineTransportMTLS)
		other.Spec.Model.Name = "another"
		foreign := deployment("tls", time.Hour, platformv1.EngineTransportMTLS)
		foreign.Namespace = "nlp"
		code, got := send(gateway("", other, foreign, b.DeepCopy()))
		Expect(code).To(Equal(http.StatusOK), got)
	},
		Entry("its Service was replaced", func(tls, _ *platformv1.InferenceDeployment) {
			meta.SetStatusCondition(&tls.Status.Conditions, metav1.Condition{Type: platformv1.ConditionAvailable, Status: metav1.ConditionFalse, Reason: platformv1.ReasonServiceConflict})
		}),
		Entry("its Service was replaced, and only the status still says TLS", func(tls, _ *platformv1.InferenceDeployment) {
			tls.Spec.EngineTransport, tls.Status.EngineTransport = platformv1.EngineTransportHTTP, platformv1.EngineTransportMTLS
			meta.SetStatusCondition(&tls.Status.Conditions, metav1.Condition{Type: platformv1.ConditionAvailable, Status: metav1.ConditionFalse, Reason: platformv1.ReasonServiceConflict})
		}),
	)

	// The first deployment is charged for the request, and the second becomes the only one allowed while the request waits.
	// Each account is read afterwards: nothing may be left on the first and nothing may have reached the second unpaid.
	Describe("a deployment that takes the place of the one a request was admitted to", func() {
		var first, second *fakeEngine
		var s *Server
		var turn func()
		ref := func(name string) *BackendRef {
			return &BackendRef{Namespace: testTenantNS, Name: name, URL: &url.URL{Scheme: schemePlain, Host: host(name) + ":8080"}}
		}
		BeforeEach(func() {
			first, second = startEngine("first"), startEngine("second")
			hosts[host("first")], hosts[host("second")] = first.addr, proxied(enginetlstest.Engine("second", testTenantNS), second)
			s = gateway(ca.Dir(enginetlstest.Gateway()), deployment("first", time.Hour, ""), deployment("second", 0, ""))
			turn = sync.OnceFunc(func() {
				edit(s, "second", func(d *platformv1.InferenceDeployment) { d.Spec.EngineTransport = platformv1.EngineTransportMTLS })
			})
		})
		refused := func() {
			GinkgoHelper()
			code, got := send(s)
			Expect(code).To(Equal(http.StatusServiceUnavailable), got)
			Expect(codeOf(got)).To(Equal(codeGrantEnded))
			Expect(first.hits()).To(BeEmpty())
			Expect(second.hits()).To(BeEmpty())
		}

		// Mutations that turn this red: put the next candidate in the first one's place, and keep the tokens of a request that was refused.
		It("gets nothing on the tokens of another's bucket", func() {
			a := newStaticCapAdmitter(0, 1000, 1)
			s.SetAdmitter(AdmissionStaticCap, thenStatic{a, turn})
			refused()
			left := func(name string) float64 { return a.limiterFor(backendKey(ref(name))).Tokens() }
			Expect(left("first")).To(BeNumerically("==", 1000))
			Expect(left("second")).To(BeNumerically("==", 1000))
			// The client's retry is judged from the start, and pays where it is served.
			code, got := send(s)
			Expect(code).To(Equal(http.StatusOK), got)
			Expect(got).To(Equal("second"))
			Expect(left("second")).To(BeNumerically("<", 1000))
		})

		It("gets nothing on another's turn", func() {
			a := newSerialPrefillAdmitter(time.Second)
			s.SetAdmitter(AdmissionSerialPrefill, thenSerial{a, turn})
			refused()
			busy, waiting := a.state(ref("first"))
			Expect(busy).To(BeFalse(), "the refused request kept the turn")
			Expect(waiting).To(BeZero())
		})

		// Mutation that turns this red: place the request anew after the wait for a slot without looking at who is first.
		It("gets nothing when the change comes during the wait for an in-flight slot", func() {
			slots := &countingSlots{first: turn}
			s.inflightLimits, s.inflight = InflightLimits{Default: 5}, slots
			refused()
			Expect(slots.held.Load()).To(BeZero(), "the refused request kept its slot")
		})
	})

	// The turn was given for the engines behind TLS, and the ones without it keep another account.
	// Mutation that turns this red: look only for a change towards TLS.
	It("refuses a request whose deployment went back to plain engines while it waited", func() {
		engine := startEngine("plain")
		hosts[host("chat")] = engine.addr
		s := gateway(ca.Dir(enginetlstest.Gateway()), deployment("chat", 0, platformv1.EngineTransportMTLS))
		s.SetAdmitter(AdmissionSerialPrefill, thenSerial{newSerialPrefillAdmitter(time.Second), sync.OnceFunc(func() {
			edit(s, "chat", func(d *platformv1.InferenceDeployment) { d.Spec.EngineTransport = platformv1.EngineTransportHTTP })
		})})
		code, got := send(s)
		Expect(code).To(Equal(http.StatusServiceUnavailable), got)
		Expect(codeOf(got)).To(Equal(codeGrantEnded))
		Expect(engine.hits()).To(BeEmpty())
		code, got = send(s)
		Expect(code).To(Equal(http.StatusOK), got)
	})

	// Mutations that turn this red: leave the model out of the look after admission, and pass a fallback's change on as an upstream error.
	It("sends nothing to a deployment that serves another model by then, as the first or as a fallback", func() {
		rename := func(d *platformv1.InferenceDeployment) { d.Spec.Model.Name = "another" }
		first, second := startEngine("first"), startEngine("second")
		hosts[host("first")], hosts[host("second")] = first.addr, second.addr
		s := gateway("", deployment("first", time.Hour, ""), deployment("second", 0, ""))
		s.SetAdmitter(AdmissionSerialPrefill, admitAfter(func() { edit(s, "first", rename) }))
		code, got := send(s)
		Expect(code).To(Equal(http.StatusServiceUnavailable), got)
		Expect(codeOf(got)).To(Equal(codeGrantEnded))
		Expect(first.hits()).To(BeEmpty())

		s = gateway("", deployment("first", time.Hour, ""), deployment("second", 0, ""))
		s.transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "first.") {
				edit(s, "second", rename)
				return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
			}
			return dial(ctx, network, addr)
		}
		failures := upstreamErrors.WithLabelValues(testTenant, testModel)
		before := testutil.ToFloat64(failures)
		code, got = send(s)
		Expect(testutil.ToFloat64(failures)-before).To(BeNumerically("==", 1), "the fallback is blamed for a request it never got")
		Expect(code).To(Equal(http.StatusServiceUnavailable), got)
		Expect(codeOf(got)).To(Equal(codeGrantEnded))
		Expect(second.hits()).To(BeEmpty())
	})

	// Reaching a deployment takes time, whether it ends in a connection or not, and the one that was charged can change in it.
	// Mutations that turn this red: look at the fallback alone, name the compared properties and leave one out, and ask only before the connection is looked for.
	DescribeTable("sends nothing once the first deployment changed while it was dialled", func(change func(*platformv1.InferenceDeployment), reached bool) {
		first, second := startEngine("first"), startEngine("second")
		hosts[host("first")], hosts[host("second")] = first.addr, second.addr
		s := gateway("", deployment("first", time.Hour, ""), deployment("second", 0, ""))
		a := newStaticCapAdmitter(0, 1000, 1)
		if reached {
			s.SetAdmitter(AdmissionStaticCap, a)
		}
		s.transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "first.") {
				if change == nil {
					Expect(s.Client.Delete(ctx, deployment("first", 0, ""))).To(Succeed())
				} else {
					edit(s, "first", change)
				}
				if !reached {
					return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
				}
			}
			return dial(ctx, network, addr)
		}
		failures := upstreamErrors.WithLabelValues(testTenant, testModel)
		before := testutil.ToFloat64(failures)
		code, got := send(s)
		Expect(code).To(Equal(http.StatusServiceUnavailable), got)
		Expect(codeOf(got)).To(Equal(codeGrantEnded))
		// Only the dial that failed is an upstream's failure.
		Expect(testutil.ToFloat64(failures) - before).To(BeNumerically("==", map[bool]int{false: 1, true: 0}[reached]))
		Expect(second.hits()).To(BeEmpty())
		for _, h := range first.hits() {
			Expect(h.body).To(BeEmpty(), "the prompt went out")
		}
		if reached {
			Expect(a.limiterFor(backendKey(&BackendRef{Namespace: testTenantNS, Name: "first"})).Tokens()).To(BeNumerically("==", 1000), "nothing was sent, and the charge stayed")
		}
	},
		Entry("its model, and the dial failed", func(d *platformv1.InferenceDeployment) { d.Spec.Model.Name = "another" }, false),
		Entry("its model, and the dial succeeded", func(d *platformv1.InferenceDeployment) { d.Spec.Model.Name = "another" }, true),
		Entry("it was deleted, and the dial failed", nil, false),
		Entry("it was deleted, and the dial succeeded", nil, true),
		Entry("it was made again under its name, and the dial failed", func(d *platformv1.InferenceDeployment) { d.UID = "another" }, false),
		Entry("it was made again under its name, and the dial succeeded", func(d *platformv1.InferenceDeployment) { d.UID = "another" }, true),
		Entry("its endpoint selection, and the dial succeeded", func(d *platformv1.InferenceDeployment) {
			d.Spec.EndpointSelection, d.Status.EndpointSelection = platformv1.EndpointSelectionDelegated, platformv1.EndpointSelectionDelegated
		}, true),
		Entry("its endpoint selection, and the dial failed", func(d *platformv1.InferenceDeployment) {
			d.Spec.EndpointSelection, d.Status.EndpointSelection = platformv1.EndpointSelectionDelegated, platformv1.EndpointSelectionDelegated
		}, false),
		// Admission and the priority went by these, and none of them had a comparison of its own.
		Entry("how many engines it has, and the dial failed", func(d *platformv1.InferenceDeployment) { d.Spec.Replicas = 3 }, false),
		Entry("its routing policy, and the dial succeeded", func(d *platformv1.InferenceDeployment) {
			d.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyLeastQueue}
		}, true),
		Entry("whether its engine takes a priority, and the dial failed", func(d *platformv1.InferenceDeployment) {
			meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: platformv1.ConditionEngineInForce, Status: metav1.ConditionTrue, Reason: "x"})
		}, false),
		Entry("its port, and the dial failed", func(d *platformv1.InferenceDeployment) { d.Spec.Port = 9999 }, false),
		Entry("its Service, and the dial succeeded", func(d *platformv1.InferenceDeployment) {
			meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: platformv1.ConditionAvailable, Status: metav1.ConditionFalse, Reason: platformv1.ReasonServiceConflict})
		}, true),
		Entry("its transport, and the dial failed", func(d *platformv1.InferenceDeployment) { d.Spec.EngineTransport = platformv1.EngineTransportMTLS }, false),
		Entry("its transport, and the dial succeeded", func(d *platformv1.InferenceDeployment) { d.Spec.EngineTransport = platformv1.EngineTransportMTLS }, true),
	)

	// HoldCap counts a backend's work through the turns it gives, and a request admitted before it began has none.
	// Mutation that turns this red: leave HoldCap out of the look after admission.
	It("sends a request admitted without a turn to no deployment that has come under HoldCap", func() {
		hold := func(d *platformv1.InferenceDeployment) {
			d.Spec.Admission = &platformv1.InferenceAdmission{Mode: platformv1.AdmissionModeHoldCap, MaxHold: &metav1.Duration{Duration: 5 * time.Second}}
			d.Status.Admission = &platformv1.InferenceAdmissionStatus{Mode: platformv1.AdmissionModeHoldCap, ObservedGeneration: d.Generation}
		}
		first, second := startEngine("first"), startEngine("second")
		hosts[host("first")], hosts[host("second")] = first.addr, second.addr
		s := gateway("", deployment("first", time.Hour, ""), deployment("second", 0, ""))
		s.SetAdmitter(AdmissionSerialPrefill, admitAfter(func() { edit(s, "first", hold) }))
		code, got := send(s)
		Expect(code).To(Equal(http.StatusServiceUnavailable), got)
		Expect(codeOf(got)).To(Equal(codeGrantEnded))
		Expect(first.hits()).To(BeEmpty())

		// The same for a fallback, which turns while the first is dialled.
		s = gateway("", deployment("first", time.Hour, ""), deployment("second", 0, ""))
		s.transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "first.") {
				edit(s, "second", hold)
				return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
			}
			return dial(ctx, network, addr)
		}
		code, got = send(s)
		Expect(code).To(Equal(http.StatusServiceUnavailable), got)
		Expect(codeOf(got)).To(Equal(codeGrantEnded))
		Expect(second.hits()).To(BeEmpty())
	})

	// Mutation that turns this red: judge the head alone.
	It("sends nothing to an older plain deployment either", func() {
		plain, encrypted := startEngine("plain"), startEngine("encrypted")
		hosts[host("plain")], hosts[host("tls")] = plain.addr, proxied(enginetlstest.Engine("tls", testTenantNS), encrypted)
		code, got := send(gateway(ca.Dir(enginetlstest.Gateway()), deployment("plain", time.Hour, ""), deployment("tls", 0, platformv1.EngineTransportMTLS)))
		Expect(code).To(Equal(http.StatusOK), got)
		Expect(got).To(Equal("encrypted"))
		Expect(plain.hits()).To(BeEmpty())
	})

	// The CRD refuses the two together, and an object from before that rule must not have its prompt sent to an address in the clear.
	// Mutation that turns this red: build a picked address's URL with http.
	It("is not sent to a picked address in the clear", func() {
		pl := placement{targets: []*BackendRef{{URL: &url.URL{Scheme: schemeTLS, Host: host("chat")}}}, pick: &pick{}}
		Expect(pl.urls()[0].Scheme).To(Equal(schemeTLS))
	})

	// kv-aware admission reads an engine's metrics from its serving port.
	// Mutation that turns this red: leave the scraper on its own plain client.
	It("answers the gateway's metrics scrapes with the same certificate", func() {
		engine := startEngine("engine")
		engine.answer = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc 0.5\n# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 3\n")
		}
		hosts[host("chat")] = proxied(enginetlstest.Engine("chat", testTenantNS), engine)
		ref := BackendRef{Namespace: testTenantNS, Name: "chat", URL: &url.URL{Scheme: schemeTLS, Host: host("chat") + ":8080"}}
		cfg := KVAwareConfig{HTTPTimeout: 5 * time.Second}
		_, err := newBackendScraper(ref, cfg.toScraperConfig()).scrape(context.Background())
		Expect(enginetls.ErrorCode(err)).To(Equal(enginetls.CodeNotConfigured))
		cfg.EngineTLS = gateway(ca.Dir(enginetlstest.Gateway())).engineTLS
		sample, err := newBackendScraper(ref, cfg.toScraperConfig()).scrape(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(sample.Waiting).To(BeEquivalentTo(3))
	})

	It("stops a gateway whose certificate directory is empty", func() {
		_, err := OpenEngineTLS(GinkgoT().TempDir())
		Expect(enginetls.ErrorCode(err)).To(Equal(enginetls.CodeCertificateMissing))
		none, err := OpenEngineTLS("")
		Expect(err).NotTo(HaveOccurred())
		Expect(none).To(BeNil())
	})
})
