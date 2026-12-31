package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls/enginetlstest"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasedriver"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
)

// What a release waits for: what each engine the gateway routes to says it serves, asked for with the tenant's own key.
var _ = Describe("the served revision of a deployment", func() {
	const name = "chat"
	var a, b *fakeEngine
	var infd *platformv1.InferenceDeployment
	var s *Server

	// serving makes an engine answer with vLLM's model list for one model at root.
	serving := func(e *fakeEngine, id, root string) {
		e.answer = func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []map[string]any{{"id": id, "root": root}}})
		}
	}
	policyFor := func(tenant, ns string, rpm, burst int32) *platformv1.GPUQuotaPolicy {
		return &platformv1.GPUQuotaPolicy{Name: tenant, Spec: platformv1.GPUQuotaPolicySpec{Tenant: tenant, TargetNamespace: ns,
			RateLimit: &platformv1.GPUQuotaRateLimit{RequestsPerMinute: rpm, Burst: burst}}}
	}
	BeforeEach(func() {
		a, b = startEngine("engine-a"), startEngine("engine-b")
		serving(a, testModel, "stub://chat/r2")
		serving(b, testModel, "stub://chat/r2")
		infd = newInfD(name, testTenantNS, testModel, 8090, time.Now())
		infd.UID, infd.Generation = "uid-infd", 7
	})
	start := func(objs ...client.Object) {
		s = newAdmissionServer("", tierStandard, AdmissionOff, nil)
		s.Client = newRouterClient(append([]client.Object{
			&corev1.Secret{Name: testSecret, Namespace: testGatewayNS, Data: map[string][]byte{
				testKey: []byte(testTenant), "other-key": []byte("other"), "no-policy-key": []byte("nobody")}},
			policyFor("other", "other-ns", 600, 10), infd}, objs...)...)
		s.LiveSlices = s.Client
	}
	both := func() []client.Object {
		return []client.Object{policyFor(testTenant, testTenantNS, 600, 10),
			engineSlice("chat-a", a.addr, true), engineSlice("chat-b", b.addr, true)}
	}
	ask := func(key string) (*httptest.ResponseRecorder, ServedRevision) {
		GinkgoHelper()
		r := httptest.NewRequest(http.MethodGet, "/v1/gpuaas/deployments/"+name+"/served-revision", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		var got ServedRevision
		if rr.Code == http.StatusOK {
			Expect(json.Unmarshal(rr.Body.Bytes(), &got)).To(Succeed())
		}
		return rr, got
	}

	// Mutation: ask the first replica only, as one request through the Service would.
	It("names every ready replica with what it says it serves", func() {
		serving(b, testModel, "stub://chat/r1")
		start(both()...)
		rr, got := ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
		Expect(got).To(Equal(ServedRevision{Namespace: testTenantNS, Name: name, UID: "uid-infd", Generation: 7, Model: testModel, Uncovered: []string{},
			Replicas: []ServedReplica{
				{Pod: "chat-a", PodUID: "uid-chat-a", Answered: true, Model: testModel, Artifact: "stub://chat/r2"},
				{Pod: "chat-b", PodUID: "uid-chat-b", Answered: true, Model: testModel, Artifact: "stub://chat/r1"},
			}}))
		Expect(a.hits()).To(HaveLen(1))
		Expect(a.hits()[0].auth).To(BeEmpty(), "the tenant's key reached an engine")
	})

	// A candidate at weight zero is asked like any other, and its answer is no proof that it serves.
	// Mutation: leave the weight out of the refusal.
	DescribeTable("says when the weights keep every request from the deployment", func(weight string, others int, refused bool) {
		if weight != "" {
			infd.Labels = map[string]string{releasesteps.OwnerLabel: releasesteps.OwnerValue}
			infd.Annotations = map[string]string{releasesteps.WeightAnnotation: strings.Replace(weight, "DIGEST", releasesteps.ArtifactDigest(&infd.Spec), 1)}
		}
		objs := both()
		for i := range others {
			objs = append(objs, newInfD("chat-old-"+strconv.Itoa(i), testTenantNS, testModel, 8091, time.Now().Add(-time.Hour)))
		}
		start(objs...)
		rr, got := ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
		Expect(got.Replicas).To(HaveLen(2))
		Expect(got.Replicas[0].Answered && got.Replicas[1].Answered).To(BeTrue(), "the replicas are asked whatever the weight")
		if refused {
			Expect(got.Refusal).To(HavePrefix("traffic_weight_zero: "))
		} else {
			Expect(got.Refusal).To(BeEmpty())
		}
	},
		Entry("a weight of zero beside the old revision", "0/DIGEST/r1.3", 1, true),
		Entry("a weight nobody can read", "half", 1, true),
		Entry("a weight given to another spec", "50/0000000000000000/r1.3", 1, true),
		Entry("a weight above zero", "5/DIGEST/r1.3", 1, false),
		Entry("no weight", "", 1, false),
		Entry("a weight of zero with nothing else to serve", "0/DIGEST/r1.3", 0, false),
	)

	// The release driver reads this answer, so the two are held to each other here.
	It("is read as a proof by the release driver, and as none at weight zero", func() {
		older := newInfD("chat-old", testTenantNS, testModel, 8091, time.Now().Add(-time.Hour))
		start(append(both(), older)...)
		srv := httptest.NewServer(s.Handler())
		defer srv.Close()
		prover := &releasedriver.ServedProver{URL: srv.URL, HTTP: srv.Client(), Now: time.Now,
			Key: func(string) (string, error) { return testKey, nil }}
		proof, err := prover.Prove(context.Background(), infd)
		Expect(err).NotTo(HaveOccurred())
		Expect(*proof).To(Equal(releasesteps.Proof{Target: releasesteps.IdentityOf(infd), Artifact: "stub://chat/r2", Answering: 2, Covered: true,
			CheckedAt: proof.CheckedAt}))
		now := infd.DeepCopy()
		// A release gave the weight, which only a deployment handed over to one can carry.
		now.Labels = map[string]string{releasesteps.OwnerLabel: releasesteps.OwnerValue}
		now.Annotations = map[string]string{releasesteps.WeightAnnotation: "0/" + releasesteps.ArtifactDigest(&infd.Spec) + "/r1.3"}
		Expect(s.Client.Update(context.Background(), now)).To(Succeed())
		proof, err = prover.Prove(context.Background(), now)
		Expect(err).NotTo(HaveOccurred())
		Expect(proof.Answering).To(Equal(2))
		Expect(proof.Covered).To(BeFalse(), "a deployment no request is sent to was proven to serve")
	})

	It("reports a revision the engine sends", func() {
		a.answer = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"data":[{"id":"other"},{"id":"`+testModel+`","root":"org/m","revision":"abc"}]}`)
		}
		start(both()...)
		_, got := ask(testKey)
		Expect(got.Replicas[0].Revision).To(Equal("abc"))
	})

	It("says why a replica gave nothing to compare, without its address", func() {
		a.answer = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }
		serving(b, "another-model", "stub://chat/r2")
		gone := httptest.NewServer(http.NotFoundHandler())
		addr := gone.Listener.Addr().String()
		gone.Close()
		junk := startEngine("junk")
		start(append(both(), engineSlice("chat-c", addr, true), engineSlice("chat-d", junk.addr, true))...)
		rr, got := ask(testKey)
		reasons := map[string]string{}
		for _, r := range got.Replicas {
			Expect(r.Answered).To(BeFalse())
			reasons[r.Pod] = r.Reason
		}
		Expect(reasons).To(Equal(map[string]string{"chat-a": "model_list_status_404", "chat-b": "model_not_listed",
			"chat-c": "no_answer", "chat-d": "model_list_unreadable"}))
		Expect(rr.Body.String()).NotTo(ContainSubstring("127.0.0.1"))
	})

	// Every endpoint a request can still get to is asked or named, whatever keeps it from being asked.
	// Mutation: leave out, one at a time, each reason servingEndpoints and endpointsIn give.
	DescribeTable("says what a request can reach and nobody asked", func(want string, edit func(*discoveryv1.EndpointSlice)) {
		odd := engineSlice("chat-odd", "127.0.0.1:9", true)
		edit(odd)
		start(append(both(), odd)...)
		rr, got := ask(testKey)
		Expect(got.Replicas).To(HaveLen(2))
		Expect(got.Replicas[0].Answered && got.Replicas[1].Answered).To(BeTrue())
		Expect(got.Uncovered).To(ConsistOf(ContainSubstring(want)))
		Expect(rr.Body.String()).NotTo(ContainSubstring("127.0.0.1"))
	},
		Entry("an endpoint with no target", "1 endpoint(s) of its Service name no Pod", func(e *discoveryv1.EndpointSlice) { e.Endpoints[0].TargetRef = nil }),
		Entry("one that is a node", "1 endpoint(s) of its Service name no Pod", func(e *discoveryv1.EndpointSlice) { e.Endpoints[0].TargetRef.Kind = "Node" }),
		Entry("one at a host name", "1 endpoint(s) of its Service name no Pod", func(e *discoveryv1.EndpointSlice) {
			e.AddressType, e.Endpoints[0].Addresses = discoveryv1.AddressTypeFQDN, []string{"engine.example"}
		}),
		Entry("one at any port", "1 endpoint(s) of its Service name no Pod", func(e *discoveryv1.EndpointSlice) { e.Ports[0].Port = nil }),
		Entry("one in a slice without ports", "1 endpoint(s) of its Service name no Pod", func(e *discoveryv1.EndpointSlice) { e.Ports = nil }),
		Entry("a Pod that is not ready", "1 endpoint(s) of its Service are not ready", func(e *discoveryv1.EndpointSlice) { e.Endpoints[0].Conditions.Ready = new(false) }),
	)

	It("asks a Pod at an IPv6 address and at every port of its slice", func() {
		six := engineSlice("chat-six", "[::1]:9", true)
		six.AddressType = discoveryv1.AddressTypeIPv6
		six.Ports = append(six.Ports, discoveryv1.EndpointPort{Port: new(int32(10))})
		start(append(both(), six)...)
		_, got := ask(testKey)
		Expect(got.Uncovered).To(BeEmpty())
		Expect(got.Replicas).To(HaveLen(4))
		Expect([]string{got.Replicas[2].Reason, got.Replicas[3].Reason}).To(Equal([]string{"no_answer", "no_answer"}))
	})

	// The Service is not in a picked request's way, and confirmPick refuses each of these.
	It("leaves out what no pick can name when a picker is in force", func() {
		infd.Spec.EndpointSelection, infd.Status.EndpointSelection = platformv1.EndpointSelectionDelegated, platformv1.EndpointSelectionDelegated
		infd.Status.EndpointPickerServiceUID, infd.Status.EngineServiceUID = pickerServiceUID, engineServiceUID
		nameless := engineSlice("chat-odd", "127.0.0.1:9", true)
		nameless.Endpoints[0].TargetRef = nil
		start(append(both(), nameless, engineSlice("chat-idle", "127.0.0.1:9", false),
			ownedSlice(sliceFor(testTenantNS, name, "chat-other", "127.0.0.1:9", true), "uid-of-an-older-service"),
			pickerSlice("chat-epp-0", "127.0.0.1:9", pickerServiceUID))...)
		_, got := ask(testKey)
		Expect(got.Uncovered).To(BeEmpty())
		Expect(got.Replicas).To(HaveLen(2))
	})

	// kube-proxy goes by the Service's name alone, and the gateway's cache holds the slices with the operator's label only.
	// Mutation: list the slices from the cache.
	It("asks the engines of a slice the cache leaves out", func() {
		start(both()...)
		serving(b, testModel, "stub://chat/r1")
		live := []client.Object{engineSlice("chat-a", a.addr, true), engineSlice("chat-b", b.addr, true)}
		s.LiveSlices = newRouterClient(live...)
		Expect(s.Client.Delete(context.Background(), engineSlice("chat-b", b.addr, true))).To(Succeed())
		_, got := ask(testKey)
		Expect(got.Replicas).To(HaveLen(2))
		Expect(got.Replicas[1].Artifact).To(Equal("stub://chat/r1"))
	})

	// A picked request goes where the cache allows, which can be behind the apiserver.
	// Mutation: leave the cache out under a picker.
	It("asks an engine only the cache still calls ready, because a picker can name it", func() {
		infd.Spec.EndpointSelection, infd.Status.EndpointSelection = platformv1.EndpointSelectionDelegated, platformv1.EndpointSelectionDelegated
		infd.Status.EndpointPickerServiceUID, infd.Status.EngineServiceUID = pickerServiceUID, engineServiceUID
		serving(b, testModel, "stub://chat/r1")
		start(append(both(), pickerSlice("chat-epp-0", "127.0.0.1:9", pickerServiceUID))...)
		s.LiveSlices = newRouterClient(engineSlice("chat-a", a.addr, true))
		_, got := ask(testKey)
		Expect(got.Uncovered).To(BeEmpty())
		Expect(got.Replicas).To(HaveLen(2), "a Pod in both is asked once")
		Expect(got.Replicas[1].Artifact).To(Equal("stub://chat/r1"))
	})

	// Mutation: fall back to the cache.
	It("refuses to check without a reader that sees every slice", func() {
		start(both()...)
		s.LiveSlices = nil
		rr, _ := ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusBadGateway))
		Expect(a.hits()).To(BeEmpty())
	})

	// Mutation: take a list that says it goes on for the whole of it.
	It("says when the list of slices is not whole", func() {
		start(both()...)
		s.LiveSlices = cutList{s.Client}
		_, got := ask(testKey)
		Expect(got.Uncovered).To(ConsistOf("the list of its endpoints is not whole"))
	})

	// Mutation: drop the second look at the slices.
	It("does not file an answer under a Pod whose address changed hands while it was asked", func() {
		start(both()...)
		plain := b.answer
		b.answer = func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			moved := engineSlice("chat-b", b.addr, true)
			Expect(s.Client.Delete(context.Background(), moved)).To(Succeed())
			moved = engineSlice("chat-new", b.addr, true)
			Expect(s.Client.Create(context.Background(), moved)).To(Succeed())
			plain(w, r)
		}
		_, got := ask(testKey)
		Expect(got.Replicas[1]).To(Equal(ServedReplica{Pod: "chat-b", PodUID: "uid-chat-b", Reason: "left_while_asked"}))
		Expect(got.Uncovered).To(ConsistOf(ContainSubstring("1 endpoint(s) were not asked")), "chat-new serves and was not asked as itself")
	})

	// Mutation: leave Uncovered empty whatever the number of replicas.
	It("says it is incomplete when there are more replicas than it asks", func() {
		objs := []client.Object{policyFor(testTenant, testTenantNS, 600, 10)}
		for i := range servedReplicaLimit + 1 {
			objs = append(objs, engineSlice("chat-"+strconv.Itoa(i), a.addr, true))
		}
		start(objs...)
		_, got := ask(testKey)
		Expect(got.Replicas).To(HaveLen(servedReplicaLimit))
		Expect(got.Uncovered).To(ConsistOf(ContainSubstring("1 endpoint(s) were not asked")))
	})

	It("says it is incomplete when the name's slices belong to two Services", func() {
		start(policyFor(testTenant, testTenantNS, 600, 10), engineSlice("chat-a", a.addr, true),
			ownedSlice(sliceFor(testTenantNS, name, "chat-b", b.addr, true), types.UID("uid-of-an-older-service")))
		_, got := ask(testKey)
		Expect(got.Uncovered).To(ConsistOf(ContainSubstring("more than one Service")))
	})

	// Mutation: keep only the first look's word on whose slices they are.
	It("says it is incomplete when a second Service takes the same Pods while they are asked", func() {
		start(both()...)
		plain := b.answer
		b.answer = func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			second := ownedSlice(engineSlice("chat-b", b.addr, true), types.UID("uid-of-a-newer-service"))
			second.Name = "chat-second"
			Expect(s.Client.Create(context.Background(), second)).To(Succeed())
			plain(w, r)
		}
		_, got := ask(testKey)
		Expect(got.Replicas).To(HaveLen(2))
		Expect(got.Uncovered).To(ConsistOf(ContainSubstring("more than one Service")))
	})

	// Mutation: stop at the first entry of the name.
	DescribeTable("reads the whole model list", func(list, reason string) {
		a.answer = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.ReplaceAll(list, "ID", testModel))
		}
		start(both()...)
		_, got := ask(testKey)
		Expect(got.Replicas[0].Reason).To(Equal(reason))
		Expect(got.Replicas[0].Answered).To(Equal(reason == ""))
		want := ""
		if reason == "" {
			want = "r2"
		}
		Expect(got.Replicas[0].Artifact).To(Equal(want))
	},
		Entry("two entries that agree", `{"data":[{"id":"ID","root":"r2"},{"id":"x","root":"r1"},{"id":"ID","root":"r2"}]}`, ""),
		Entry("an older root second", `{"data":[{"id":"ID","root":"r2"},{"id":"ID","root":"r1"}]}`, "model_listed_with_conflict"),
		Entry("an older revision second", `{"data":[{"id":"ID","root":"r2","revision":"b"},{"id":"ID","root":"r2","revision":"a"}]}`, "model_listed_with_conflict"),
		Entry("no root second", `{"data":[{"id":"ID","root":"r2"},{"id":"ID"}]}`, "model_listed_with_conflict"),
		Entry("an adapter", `{"data":[{"id":"ID","root":"r2","parent":"base"}]}`, "model_is_an_adapter"),
		Entry("a key given twice", `{"data":[{"id":"ID","root":"r1","root":"r2"}]}`, "model_list_unreadable"),
		// Each look-alike folds to the field's name, and a struct would take its value.
		Entry("a root in another case beside it", `{"data":[{"id":"ID","root":"r2","Root":"r1"}]}`, ""),
		Entry("only a root in another case", `{"data":[{"id":"ID","root":"r2"},{"id":"ID","Root":"r2"}]}`, "model_listed_with_conflict"),
		Entry("a list in another case", `{"data":[{"id":"ID","root":"r2"}],"Data":[{"id":"ID","root":"r1"}]}`, ""),
		Entry("a second list", `{"data":[{"id":"ID","root":"r2"}]}{"data":[]}`, "model_list_unreadable"),
	)

	// The long s folds to s, so a struct would read the second value as the revision.
	// Mutation: read the entries into a struct.
	It("takes a field under its exact name only", func() {
		a.answer = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"data":[{"id":"`+testModel+`","root":"r2","revision":"old","revi\u017fion":"new"}]}`)
		}
		b.answer = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"data":[{"id":"`+testModel+`","root":"r2","revi\u017fion":"new"}]}`)
		}
		start(both()...)
		_, got := ask(testKey)
		Expect(got.Replicas[0].Revision).To(Equal("old"))
		Expect(got.Replicas[1].Answered).To(BeTrue())
		Expect(got.Replicas[1].Revision).To(BeEmpty())
	})

	// Mutation: ask a Pod at its first address only.
	It("asks a Pod at every address it is given", func() {
		serving(b, testModel, "stub://chat/r1")
		second := engineSlice("chat-a", b.addr, true)
		second.Name = "chat-a-second"
		start(policyFor(testTenant, testTenantNS, 600, 10), engineSlice("chat-a", a.addr, true), second)
		_, got := ask(testKey)
		Expect(got.Uncovered).To(BeEmpty())
		Expect(got.Replicas).To(HaveLen(2))
		Expect([]string{got.Replicas[0].Artifact, got.Replicas[1].Artifact}).To(ConsistOf("stub://chat/r2", "stub://chat/r1"))
	})

	// Mutation: take the first Pod an address is listed for.
	It("does not say whose answer it is while two Pods are listed at one address", func() {
		start(policyFor(testTenant, testTenantNS, 600, 10), engineSlice("chat-a", a.addr, true), engineSlice("chat-b", a.addr, true))
		_, got := ask(testKey)
		for _, r := range got.Replicas {
			Expect(r.Reason).To(Equal("left_while_asked"))
		}
	})

	// Mutation: look at the address's holders only after the replicas answered.
	It("does not say whose answer it is when one of two Pods at an address left meanwhile", func() {
		start(policyFor(testTenant, testTenantNS, 600, 10), engineSlice("chat-a", a.addr, true), engineSlice("chat-b", a.addr, true))
		plain, once := a.answer, sync.Once{}
		a.answer = func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			once.Do(func() {
				Expect(s.Client.Delete(context.Background(), engineSlice("chat-b", a.addr, true))).To(Succeed())
			})
			plain(w, r)
		}
		_, got := ask(testKey)
		Expect(got.Replicas).To(HaveLen(2))
		for _, r := range got.Replicas {
			Expect(r.Reason).To(Equal("left_while_asked"))
		}
	})

	// Mutation: keep the first slice's word on whether a Pod drains.
	It("calls a Pod draining when one of its two slices does", func() {
		old := engineSlice("chat-a", a.addr, false)
		old.Name, old.Endpoints[0].Conditions.Terminating = "chat-zz", new(true)
		start(policyFor(testTenant, testTenantNS, 600, 10), engineSlice("chat-a", a.addr, true), old)
		_, got := ask(testKey)
		Expect(got.Replicas).To(HaveLen(1))
		Expect(got.Replicas[0].Draining).To(BeTrue())
	})

	DescribeTable("refuses a caller the tenant's own requests would be refused for", func(key string, code int) {
		start(both()...)
		rr, _ := ask(key)
		Expect(rr.Code).To(Equal(code), rr.Body.String())
		Expect(a.hits()).To(BeEmpty())
	},
		Entry("no such key", "wrong", http.StatusUnauthorized),
		Entry("a tenant with no policy", "no-policy-key", http.StatusForbidden),
		// The other tenant's namespace holds no deployment of this name, and it learns nothing about this one.
		Entry("another tenant", "other-key", http.StatusNotFound),
	)

	It("does not find a deployment whose Service is somebody else's", func() {
		infd = withAvailable(infd, metav1.ConditionFalse, wireServiceConflict)
		start(both()...)
		rr, _ := ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusNotFound))
		Expect(a.hits()).To(BeEmpty())
	})

	// Two older deployments of the same model take both attempts a request has, so this one is Ready and never reached.
	// Mutation: look for the deployment among all candidates.
	DescribeTable("answers only for a deployment a request can reach", func(others int, edit func(*platformv1.InferenceDeployment), code int) {
		all := []*platformv1.InferenceDeployment{infd}
		objs := both()
		for i := range others {
			o := newInfD("older-"+strconv.Itoa(i), testTenantNS, testModel, 8090, time.Now().Add(-time.Hour))
			all, objs = append(all, o), append(objs, o)
		}
		for _, d := range all {
			edit(d)
		}
		start(objs...)
		rr, _ := ask(testKey)
		Expect(rr.Code).To(Equal(code), rr.Body.String())
	},
		Entry("second in line", 1, func(*platformv1.InferenceDeployment) {}, http.StatusOK),
		Entry("third in line", 2, func(*platformv1.InferenceDeployment) {}, http.StatusNotFound),
		Entry("third, under a policy that can put it first", 2, func(d *platformv1.InferenceDeployment) {
			d.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyRoundRobin}
		}, http.StatusOK),
		Entry("behind a plain one and HoldCap itself", 1, func(d *platformv1.InferenceDeployment) {
			if d.Name == name {
				d.Spec.Admission = &platformv1.InferenceAdmission{Mode: platformv1.AdmissionModeHoldCap, MaxHold: &metav1.Duration{Duration: time.Second}}
				d.Status.Admission = &platformv1.InferenceAdmissionStatus{Mode: platformv1.AdmissionModeHoldCap, ObservedGeneration: d.Generation}
			}
		}, http.StatusNotFound),
	)

	It("does not answer for a deployment whose every request the shared store refuses", func() {
		infd.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyPrefixAffinity}
		start(both()...)
		rr, _ := ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusOK))
		s.sharedStore = true
		rr, _ = ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusNotFound))
	})

	// Mutation: leave the rate limit out.
	It("takes each check from the tenant's rate limit", func() {
		start(policyFor(testTenant, testTenantNS, 1, 1), engineSlice("chat-a", a.addr, true))
		rr, _ := ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusOK))
		rr, _ = ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusTooManyRequests))
		Expect(rr.Header().Get("Retry-After")).NotTo(BeEmpty())
		Expect(a.hits()).To(HaveLen(1))
	})

	// Mutation: let a tenant have as many checks as the gateway runs.
	It("does not let one tenant's hanging engine hold up another tenant's check", func() {
		var entered atomic.Int32
		hanging := make(chan struct{})
		// Registered after the engine, so a failed expectation lets it go before its server waits for it.
		release := sync.OnceFunc(func() { close(hanging) })
		DeferCleanup(release)
		a.answer = func(w http.ResponseWriter, _ *http.Request) {
			entered.Add(1)
			<-hanging
			_, _ = io.WriteString(w, `{"data":[]}`)
		}
		others := newInfD(name, "other-ns", testModel, 8090, time.Now())
		start(policyFor(testTenant, testTenantNS, 600, 100), engineSlice("chat-a", a.addr, true),
			others, sliceFor("other-ns", name, "chat-o", b.addr, true))
		done := make(chan int, 1)
		go func() {
			defer GinkgoRecover()
			rr, _ := ask(testKey)
			done <- rr.Code
		}()
		Eventually(entered.Load).Should(BeEquivalentTo(1))
		for range servedChecks {
			rr, _ := ask(testKey)
			Expect(rr.Code).To(Equal(http.StatusTooManyRequests))
		}
		rr, got := ask("other-key")
		release()
		Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
		Expect(got.Replicas).To(HaveLen(1))
		Expect(<-done).To(Equal(http.StatusOK))
		rr, _ = ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusOK), "a finished check gives the tenant its turn back")
	})

	It("bounds the checks of all tenants together", func() {
		var runs servedRuns
		for i := range servedChecks {
			_, refused := runs.begin(strconv.Itoa(i))
			Expect(refused).To(BeZero())
		}
		_, refused := runs.begin("one more")
		Expect(refused).To(Equal(http.StatusServiceUnavailable))
	})

	// A surge rollout deletes the old Pod and lets it drain, and no Deployment count includes it by then.
	// Mutation: ask only the ready ones.
	It("asks an engine that is being deleted and still answers", func() {
		serving(b, testModel, "stub://chat/r1")
		old := engineSlice("chat-b", b.addr, false)
		old.Endpoints[0].Conditions.Serving, old.Endpoints[0].Conditions.Terminating = new(true), new(true)
		start(policyFor(testTenant, testTenantNS, 600, 10), engineSlice("chat-a", a.addr, true), old)
		_, got := ask(testKey)
		Expect(got.Replicas).To(HaveLen(2))
		Expect(got.Replicas[0].Draining).To(BeFalse())
		Expect(got.Replicas[1]).To(Equal(ServedReplica{Pod: "chat-b", PodUID: "uid-chat-b", Draining: true, Answered: true,
			Model: testModel, Artifact: "stub://chat/r1"}))
	})

	// The engines answer the check directly, so only the picker's own state says that no request reaches them.
	// Mutation: leave the picker out of the answer, or its conflict or its readiness out of pickerFor.
	DescribeTable("says why a delegated deployment's requests are refused, as a chat request finds it", func(want string, edit func(*platformv1.InferenceDeployment), pickers ...string) {
		infd.Spec.EndpointSelection, infd.Status.EndpointSelection = platformv1.EndpointSelectionDelegated, platformv1.EndpointSelectionDelegated
		infd.Status.EndpointPickerServiceUID, infd.Status.EngineServiceUID = pickerServiceUID, engineServiceUID
		edit(infd)
		p := startPicker(func(context.Context, int, pickAsk) *extprocv3.ProcessingResponse { return names(a.addr) })
		objs := both()
		for _, service := range pickers {
			objs = append(objs, pickerSlice("chat-epp-0", p.addr, types.UID(service)))
		}
		start(objs...)
		rr, got := ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())
		Expect(p.asked()).To(BeEmpty(), "a check is no request for the picker to place")
		Expect(got.Replicas).To(HaveLen(2))
		for _, r := range got.Replicas {
			Expect(r.Answered).To(BeTrue(), "what a replica said does not depend on the picker")
			Expect(r.Artifact).To(Equal("stub://chat/r2"))
		}
		chat := httptest.NewRecorder()
		s.Handler().ServeHTTP(chat, authedRequest(`{"model":"`+testModel+`","messages":[{"role":"user","content":"hello"}]}`))
		if want == "" {
			Expect(got.Refusal).To(BeEmpty())
			// The stub engine has only a model list, so what counts is that the picker placed the request and the engine got it.
			Expect(p.asked()).To(HaveLen(1))
			Expect(a.hits()).To(HaveLen(2))
			return
		}
		Expect(got.Refusal).To(HavePrefix("endpoint_picker_unavailable: "))
		Expect(got.Refusal).To(ContainSubstring(want))
		Expect(chat.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(chat.Body.String()).To(ContainSubstring(want))
	},
		Entry("nothing, while its picker is ready", "", func(*platformv1.InferenceDeployment) {}, pickerServiceUID),
		Entry("no picker Pod is ready", "has no ready Pod", func(*platformv1.InferenceDeployment) {}),
		Entry("the picker is behind another Service", "has no ready Pod", func(*platformv1.InferenceDeployment) {}, "uid-of-the-replacement"),
		Entry("the picker's name is somebody else's", "is held by something else", func(d *platformv1.InferenceDeployment) {
			d.Status.Conditions = append(d.Status.Conditions, metav1.Condition{Type: platformv1.ConditionDelegatedRoutingReady,
				Status: metav1.ConditionFalse, Reason: platformv1.ReasonDelegatedRoutingConflict, LastTransitionTime: metav1.Now()})
		}, pickerServiceUID),
	)

	It("does not refuse a deployment whose first picker has not started, because the Service serves", func() {
		infd.Spec.EndpointSelection = platformv1.EndpointSelectionDelegated
		start(both()...)
		_, got := ask(testKey)
		Expect(got.Refusal).To(BeEmpty())
	})

	// Mutation: ask for the picker before the engines.
	It("counts a picker that went away while the engines answered", func() {
		infd.Spec.EndpointSelection, infd.Status.EndpointSelection = platformv1.EndpointSelectionDelegated, platformv1.EndpointSelectionDelegated
		infd.Status.EndpointPickerServiceUID, infd.Status.EngineServiceUID = pickerServiceUID, engineServiceUID
		picker := pickerSlice("chat-epp-0", "127.0.0.1:9", pickerServiceUID)
		start(append(both(), picker)...)
		plain := b.answer
		b.answer = func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			Expect(s.Client.Delete(context.Background(), picker)).To(Succeed())
			plain(w, r)
		}
		_, got := ask(testKey)
		Expect(got.Refusal).To(ContainSubstring("has no ready Pod"))
	})

	// The real proxy and real handshakes, at the Pods' addresses, with the certificate that names the Service only.
	Describe("behind mutual TLS", func() {
		var ca *enginetlstest.CA
		BeforeEach(func() {
			ca = enginetlstest.NewCA(GinkgoTB())
			infd.Spec.EngineTransport, infd.Status.EngineTransport = platformv1.EngineTransportMTLS, platformv1.EngineTransportMTLS
		})
		withCertificate := func(leaf enginetlstest.Leaf) {
			GinkgoHelper()
			t, err := OpenEngineTLS(ca.Dir(leaf))
			Expect(err).NotTo(HaveOccurred())
			s.UseEngineTLS(t)
		}
		proxied := func(e *fakeEngine, leaf enginetlstest.Leaf) string { return behindEngineTLS(ca.Dir(leaf), e) }
		right := enginetlstest.Engine(name, testTenantNS)

		// Mutations: ask over the plain transport, expect the address as the engine's name, and dial the name instead of the Pod.
		DescribeTable("asks each engine with the gateway's certificate", func(second string) {
			serving(b, testModel, second)
			start(policyFor(testTenant, testTenantNS, 600, 10),
				engineSlice("chat-a", proxied(a, right), true), engineSlice("chat-b", proxied(b, right), true))
			withCertificate(enginetlstest.Gateway())
			_, got := ask(testKey)
			Expect(got.Uncovered).To(BeEmpty())
			Expect(got.Refusal).To(BeEmpty())
			Expect(got.Replicas).To(Equal([]ServedReplica{
				{Pod: "chat-a", PodUID: "uid-chat-a", Answered: true, Model: testModel, Artifact: "stub://chat/r2"},
				{Pod: "chat-b", PodUID: "uid-chat-b", Answered: true, Model: testModel, Artifact: second},
			}))
			Expect(a.hits()).To(HaveLen(1))
			Expect(a.hits()[0].auth).To(BeEmpty(), "the tenant's key reached an engine")
			Expect(b.hits()).To(HaveLen(1))
		},
			Entry("one that agrees", "stub://chat/r2"),
			Entry("one that disagrees", "stub://chat/r1"),
		)

		// Each engine would answer a plain request at its own address, so a check that fell back to one would be seen.
		// Mutations: fall back to the plain transport on any TLS failure, or without a certificate, and leave the code out of the reason.
		DescribeTable("says why an engine gave no answer, and never asks in the clear", func(want string, gateway *enginetlstest.Leaf, at func() string) {
			start(policyFor(testTenant, testTenantNS, 600, 10), engineSlice("chat-a", at(), true))
			if gateway != nil {
				withCertificate(*gateway)
			}
			_, got := ask(testKey)
			Expect(got.Replicas).To(Equal([]ServedReplica{{Pod: "chat-a", PodUID: "uid-chat-a", Reason: want}}))
			Expect(a.hits()).To(BeEmpty())
		},
			Entry("an engine that has no TLS", enginetls.CodeHandshakeFailed, new(enginetlstest.Gateway()), func() string { return a.addr }),
			Entry("another tenant's engine", enginetls.CodeHandshakeFailed, new(enginetlstest.Gateway()),
				func() string { return proxied(a, enginetlstest.Engine(name, "nlp")) }),
			Entry("a gateway without a certificate", enginetls.CodeNotConfigured, nil, func() string { return a.addr }),
			Entry("a gateway whose certificate has expired", enginetls.CodeCertificateExpired,
				&enginetlstest.Leaf{URI: enginetls.GatewayURI, Usage: enginetlstest.Gateway().Usage, Expired: true}, func() string { return proxied(a, right) }),
			Entry("a gateway the engine does not know", enginetls.CodePeerRefused,
				&enginetlstest.Leaf{URI: "spiffe://gpuaas/other", Usage: enginetlstest.Gateway().Usage}, func() string { return proxied(a, right) }),
		)

		// The status keeps TLS on until no engine expects it, and a request goes by it as well.
		// Mutation: read the spec alone.
		It("asks over TLS while only the status still says so", func() {
			infd.Spec.EngineTransport = platformv1.EngineTransportHTTP
			start(policyFor(testTenant, testTenantNS, 600, 10), engineSlice("chat-a", proxied(a, right), true))
			withCertificate(enginetlstest.Gateway())
			_, got := ask(testKey)
			Expect(got.Replicas[0].Answered).To(BeTrue(), got.Replicas[0].Reason)
		})

		// A picked request goes to the address itself, which no certificate names, so an engine that answered here would serve nobody.
		// Mutation: expect the Service's name under a picker as well.
		It("does not vouch for an engine that a picked request cannot verify", func() {
			infd.Spec.EndpointSelection, infd.Status.EndpointSelection = platformv1.EndpointSelectionDelegated, platformv1.EndpointSelectionDelegated
			infd.Status.EndpointPickerServiceUID, infd.Status.EngineServiceUID = pickerServiceUID, engineServiceUID
			start(policyFor(testTenant, testTenantNS, 600, 10), engineSlice("chat-a", proxied(a, right), true),
				pickerSlice("chat-epp-0", "127.0.0.1:9", pickerServiceUID))
			withCertificate(enginetlstest.Gateway())
			_, got := ask(testKey)
			Expect(got.Replicas[0].Reason).To(Equal(enginetls.CodeHandshakeFailed))
		})
	})

	// Pods past the first servedParallel wait for one that has answered, which is after the change.
	// Mutations: look at the deployment once for the check, look at its transport alone, and leave the change out of the answer.
	DescribeTable("asks nobody in the clear once TLS was asked for while the check ran", func(change func(), refusal string) {
		objs := []client.Object{policyFor(testTenant, testTenantNS, 600, 10)}
		for i := range servedParallel + 1 {
			objs = append(objs, engineSlice("chat-"+strconv.Itoa(i), a.addr, true))
		}
		start(objs...)
		plain, once := a.answer, sync.Once{}
		a.answer = func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			once.Do(change)
			plain(w, r)
		}
		_, got := ask(testKey)
		Expect(len(a.hits())).To(BeNumerically("<=", servedParallel))
		Expect(got.Uncovered).To(ConsistOf(ContainSubstring("changed while the engines were asked")))
		if refusal == "" {
			Expect(got.Refusal).To(BeEmpty())
		} else {
			Expect(got.Refusal).To(HavePrefix(refusal))
		}
	},
		Entry("of the deployment itself", func() {
			edit(s, name, func(d *platformv1.InferenceDeployment) { d.Spec.EngineTransport = platformv1.EngineTransportMTLS })
		}, ""),
		Entry("of another one of its model", func() {
			o := newInfD("other", testTenantNS, testModel, 8090, time.Now())
			o.Spec.EngineTransport = platformv1.EngineTransportMTLS
			Expect(s.Client.Create(context.Background(), o)).To(Succeed())
		}, enginetls.CodeRequired+": "),
		Entry("of the model it is renamed to", func() {
			o := newInfD("other", testTenantNS, "renamed", 8090, time.Now())
			o.Spec.EngineTransport = platformv1.EngineTransportMTLS
			Expect(s.Client.Create(context.Background(), o)).To(Succeed())
			edit(s, name, func(d *platformv1.InferenceDeployment) { d.Spec.Model.Name = "renamed" })
		}, enginetls.CodeRequired+": "),
	)

	// A pick is confirmed by the Service recorded now, and its picker by the state it has now.
	// Mutations: leave the change out of the answer, and judge the picker by the look the check began with.
	DescribeTable("does not vouch for a delegated deployment that changed while its engines answered", func(refusal string, change func(*platformv1.InferenceDeployment)) {
		infd.Spec.EndpointSelection, infd.Status.EndpointSelection = platformv1.EndpointSelectionDelegated, platformv1.EndpointSelectionDelegated
		infd.Status.EndpointPickerServiceUID, infd.Status.EngineServiceUID = pickerServiceUID, engineServiceUID
		start(append(both(), pickerSlice("chat-epp-0", "127.0.0.1:9", pickerServiceUID))...)
		plain := b.answer
		b.answer = func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			edit(s, name, change)
			plain(w, r)
		}
		_, got := ask(testKey)
		Expect(got.Uncovered).To(ConsistOf(ContainSubstring("changed while the engines were asked")))
		Expect(got.Refusal).To(ContainSubstring(refusal))
	},
		Entry("its engines are behind another Service", "", func(d *platformv1.InferenceDeployment) { d.Status.EngineServiceUID = "uid-of-the-replacement" }),
		Entry("its picker's name went to somebody else", "is held by something else", func(d *platformv1.InferenceDeployment) {
			d.Status.Conditions = append(d.Status.Conditions, metav1.Condition{Type: platformv1.ConditionDelegatedRoutingReady,
				Status: metav1.ConditionFalse, Reason: platformv1.ReasonDelegatedRoutingConflict, LastTransitionTime: metav1.Now()})
		}),
	)

	// Mutation: answer 502, as for a lookup that failed.
	It("refuses as a chat request is refused when only plain deployments are left for a model that asks for TLS", func() {
		tls := withAvailable(newInfD("tls", testTenantNS, testModel, 8090, time.Now()), metav1.ConditionFalse, wireServiceConflict)
		tls.Spec.EngineTransport = platformv1.EngineTransportMTLS
		start(append(both(), tls)...)
		rr, _ := ask(testKey)
		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(rr.Body.String()).To(ContainSubstring(enginetls.CodeRequired))
		Expect(a.hits()).To(BeEmpty())
	})

	// Mutation: pass the fields on whatever their length.
	It("does not pass on an address or a revision that is far too long", func() {
		long := strings.Repeat("x", servedFieldLimit+1)
		serving(a, testModel, long)
		b.answer = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"data":[{"id":"`+testModel+`","root":"org/m","revision":"`+long+`"}]}`)
		}
		start(both()...)
		_, got := ask(testKey)
		for _, r := range got.Replicas {
			Expect(r.Reason).To(Equal("model_list_unreadable"))
			Expect(r.Artifact + r.Revision).To(BeEmpty())
		}
	})
})

// cutList is a reader whose lists say that more follows.
type cutList struct{ client.Reader }

func (c cutList) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	defer l.SetContinue("more")
	return c.Reader.List(ctx, l, opts...)
}
