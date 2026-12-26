package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
)

const (
	proxyImage   = "registry.example/engine-proxy@sha256:1"
	engineIssuer = "gpuaas-engine-ca"
)

func overMTLS(infd *platformv1.InferenceDeployment) *platformv1.InferenceDeployment {
	infd.Spec.EngineTransport = platformv1.EngineTransportMTLS
	return infd
}

// Mutations that turn this red: leave the engine's address out of its arguments, mount the certificate into the engine, leave a probe on the serving port, render the proxy as an ordinary container, and drop its startup probe.
func TestAnEngineBehindMutualTLSIsRenderedForTheGatewayAlone(t *testing.T) {
	r := &InferenceDeploymentReconciler{EngineProxyImage: proxyImage, EngineMTLSIssuer: engineIssuer, ModelFetchImage: fetchImage}
	for name, infd := range map[string]*platformv1.InferenceDeployment{
		"generic":         genericInfD(),
		"vllm":            engineInfD(platformv1.AdmissionModeOff),
		"generic fetched": fetched(genericInfD()),
	} {
		t.Run(name, func(t *testing.T) {
			plain, dep := &appsv1.Deployment{}, &appsv1.Deployment{}
			r.mutateDeployment(infd, plain, "", engineCache{})
			r.mutateDeployment(overMTLS(infd.DeepCopy()), dep, "", engineCache{})
			pod := dep.Spec.Template.Spec
			engine := pod.Containers[0]
			if len(pod.Containers) != 1 || !slices.Contains(engine.Args, engineLoopbackArg) {
				t.Errorf("the engine is started with %v", engine.Args)
			}
			for _, m := range engine.VolumeMounts {
				if m.Name == engineTLSVolume {
					t.Error("the engine, whose image the tenant chooses, is given the private key")
				}
			}
			for _, p := range []*corev1.Probe{engine.StartupProbe, engine.ReadinessProbe, engine.LivenessProbe} {
				if p != nil && (p.HTTPGet.Port.IntValue() != enginetls.OpsPort || p.HTTPGet.Path != "/health") {
					t.Errorf("the kubelet, which has no certificate, probes %+v", p.HTTPGet)
				}
			}
			if a := dep.Spec.Template.Annotations[renderedEngineAnnotation]; name == "vllm" && !strings.Contains(a, engineLoopbackArg) {
				t.Errorf("the recorded engine leaves out an argument: %s", a)
			}
			proxy := pod.InitContainers[len(pod.InitContainers)-1]
			if proxy.Name != engineProxyName || proxy.RestartPolicy == nil || *proxy.RestartPolicy != corev1.ContainerRestartPolicyAlways ||
				proxy.StartupProbe == nil || proxy.StartupProbe.HTTPGet.Path != "/live" || proxy.ReadinessProbe == nil {
				t.Fatalf("the engine can start before the proxy holds the port: %+v", proxy)
			}
			if want := fmt.Sprintf("--port=%d", servingPort(infd)); !slices.Contains(proxy.Args, want) || proxy.Image != proxyImage {
				t.Errorf("proxy %s %v, want %s", proxy.Image, proxy.Args, want)
			}
			v := pod.Volumes[len(pod.Volumes)-1]
			if v.Secret == nil || v.Secret.SecretName != infd.Name+engineTLSSuffix+"-"+string(infd.UID) || v.Secret.Optional != nil {
				t.Errorf("the certificate is mounted from %+v", v)
			}

			// Turned off again, nothing of it stays.
			r.mutateDeployment(infd, dep, "", engineCache{})
			got, _ := yaml.Marshal(dep.Spec)
			want, _ := yaml.Marshal(plain.Spec)
			if string(got) != string(want) {
				t.Errorf("turned off, the Deployment is\n%s\nand was\n%s", got, want)
			}
		})
	}
}

// The autoscaler has no certificate either, and two templates are mixed while one replaces the other.
// Mutation that turns this red: choose the port by the spec.
func TestTheAutoscalerReadsEachEngineWhereThatEngineAnswersIt(t *testing.T) {
	infd := overMTLS(genericInfD())
	if got := engineMetricsPort(infd, &corev1.Pod{}); got != 8080 {
		t.Errorf("an engine from before mutual TLS is read on %d", got)
	}
	behind := &corev1.Pod{Annotations: map[string]string{engineTransportAnnotation: platformv1.EngineTransportMTLS}}
	infd.Spec.EngineTransport = ""
	if got := engineMetricsPort(infd, behind); got != enginetls.OpsPort {
		t.Errorf("an engine behind the proxy is read on %d", got)
	}
}

// Two sides of one agreement that no compiler sees.
func TestTheManifestsAgreeWithTheProxy(t *testing.T) {
	root := filepath.Join("..", "..", "config")
	raw, err := os.ReadFile(filepath.Join(root, "gateway-engine-mtls", "certificate.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(raw, &u.Object); err != nil {
		t.Fatal(err)
	}
	uris, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "uris")
	usages, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "usages")
	if !slices.Equal(uris, []string{enginetls.GatewayURI}) || !slices.Contains(usages, "client auth") || slices.Contains(usages, "server auth") {
		t.Errorf("the gateway asks for %v with %v, and the proxy lets %s in", uris, usages, enginetls.GatewayURI)
	}
	bundle, err := os.ReadFile(filepath.Join(root, "tenant", "bundle.yaml.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	_, manager, _ := strings.Cut(string(bundle), "name: allow-manager-to-engines")
	manager, _, _ = strings.Cut(manager, "\n---\n")
	if want := fmt.Sprintf("{protocol: TCP, port: %d}", enginetls.OpsPort); !strings.Contains(manager, want) {
		t.Errorf("a tenant's policies do not let the autoscaler reach %s", want)
	}
}

// terminatingEngine is an engine Pod of an earlier template in its drain, and staleEndpoint an address the Service still has for one that is gone.
// Each returns how it ends.
func terminatingEngine(name, transport string) func() {
	GinkgoHelper()
	p := &corev1.Pod{Namespace: "engine-tls", Name: name + "-old", Labels: map[string]string{instanceLabel: name, appNameLabel: "inferencedeployment"},
		Finalizers: []string{"example.com/draining"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "engine"}}}}
	if transport == platformv1.EngineTransportMTLS {
		p.Annotations = map[string]string{engineTransportAnnotation: transport}
	}
	Expect(k8sClient.Create(context.Background(), p)).To(Succeed())
	Expect(k8sClient.Delete(context.Background(), p, client.GracePeriodSeconds(0))).To(Succeed())
	return func() {
		GinkgoHelper()
		Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(p), p)).To(Succeed())
		p.Finalizers = nil
		Expect(k8sClient.Update(context.Background(), p)).To(Succeed())
	}
}

func staleEndpoint(name, _ string) func() {
	GinkgoHelper()
	s := &discoveryv1.EndpointSlice{Namespace: "engine-tls", Name: name + "-stale", Labels: map[string]string{discoveryv1.LabelServiceName: name}, AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"192.0.2.7"}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "gone", UID: "gone"}}}}
	Expect(k8sClient.Create(context.Background(), s)).To(Succeed())
	return func() {
		GinkgoHelper()
		Expect(k8sClient.Delete(context.Background(), s)).To(Succeed())
	}
}

// refusedStatus fails every status write.
type refusedStatus struct{ client.Client }

func (refusedStatus) Status() client.SubResourceWriter { return refusedWriter{} }

type refusedWriter struct{ client.SubResourceWriter }

func (refusedWriter) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	return errors.New("the status was not written")
}

var _ = Describe("mutual TLS to the engines", func() {
	const ns = "engine-tls"
	ctx := context.Background()
	var r *InferenceDeploymentReconciler
	BeforeEach(func() {
		r = &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), EngineProxyImage: proxyImage, EngineMTLSIssuer: engineIssuer}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{Name: ns}))).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.DeleteAllOf(ctx, &platformv1.InferenceDeployment{}, client.InNamespace(ns))).To(Succeed())
			Expect(k8sClient.DeleteAllOf(ctx, &appsv1.Deployment{}, client.InNamespace(ns))).To(Succeed())
			Expect(k8sClient.DeleteAllOf(ctx, newCertificate(), client.InNamespace(ns))).To(Succeed())
		})
	})
	in := func(infd *platformv1.InferenceDeployment, name string) *platformv1.InferenceDeployment {
		infd.Name, infd.Namespace = name, ns
		return infd
	}
	look := func(name string) *platformv1.InferenceDeployment {
		GinkgoHelper()
		key := types.NamespacedName{Namespace: ns, Name: name}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		var d platformv1.InferenceDeployment
		Expect(k8sClient.Get(ctx, key, &d)).To(Succeed())
		return &d
	}
	rollOut := func(name string) {
		GinkgoHelper()
		var dep appsv1.Deployment
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &dep)).To(Succeed())
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		Expect(k8sClient.Status().Update(ctx, &dep)).To(Succeed())
	}
	inForce := func(d *platformv1.InferenceDeployment) string {
		c := meta.FindStatusCondition(d.Status.Conditions, platformv1.ConditionEngineTransportInForce)
		if c == nil {
			return "none"
		}
		return string(c.Status) + " " + c.Reason
	}
	issued := func(name, status string) {
		GinkgoHelper()
		u := newCertificate()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + engineTLSSuffix}, u)).To(Succeed())
		Expect(unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", "status": status, "reason": "Said", "message": "by cert-manager",
			"lastTransitionTime": "2026-12-26T00:00:00Z"}}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, u)).To(Succeed())
	}

	// Mutations that turn this red: drop any one of the rules on spec.engineTransport.
	DescribeTable("is refused by the API server where it cannot work", func(want string, change func(*platformv1.InferenceDeployment)) {
		d := in(overMTLS(genericInfD()), "refused")
		change(d)
		Expect(k8sClient.Create(ctx, d, client.DryRunAll)).To(MatchError(ContainSubstring(want)))
	},
		Entry("KServe", "engineTransport MTLS refuses backend KServe", func(d *platformv1.InferenceDeployment) { d.Spec.Backend = platformv1.BackendKServe }),
		Entry("a picker", "engineTransport MTLS refuses endpointSelection Delegated", func(d *platformv1.InferenceDeployment) {
			d.Spec.EndpointSelection = platformv1.EndpointSelectionDelegated
		}),
		Entry("the ops port", "engineTransport MTLS refuses port 18081", func(d *platformv1.InferenceDeployment) { d.Spec.Port = enginetls.OpsPort }),
		Entry("Triton", "engineTransport MTLS refuses engine.triton", func(d *platformv1.InferenceDeployment) {
			d.Spec.GPUCount = 1
			d.Spec.Engine = &platformv1.InferenceEngine{Triton: &platformv1.TritonEngine{Profile: "26.10-vllm-a10g", ModelRevision: measuredRevision, DefaultMaxTokens: 16}}
			d.Spec.Image = "x@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b"
		}),
		Entry("a third transport", "engineTransport", func(d *platformv1.InferenceDeployment) { d.Spec.EngineTransport = "Plain" }),
	)

	// Mutation that turns this red: render without looking at the flags.
	It("renders nothing while the operator cannot issue or serve a certificate", func() {
		Expect(k8sClient.Create(ctx, in(overMTLS(genericInfD()), "no-flags"))).To(Succeed())
		for _, half := range []func(){func() { r.EngineProxyImage = "" }, func() { r.EngineProxyImage, r.EngineMTLSIssuer = proxyImage, "" }} {
			half()
			d := look("no-flags")
			Expect(meta.FindStatusCondition(d.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonEngineTLSUnavailable))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(d), &appsv1.Deployment{})).NotTo(Succeed())
		}
	})

	// Mutation that turns this red: adopt whatever holds the Certificate's name.
	It("renders nothing on somebody else's Certificate", func() {
		u := newCertificate()
		u.SetName("taken" + engineTLSSuffix)
		u.SetNamespace(ns)
		u.Object["spec"] = map[string]any{"secretName": "theirs", "dnsNames": []any{"theirs"}, "issuerRef": map[string]any{"name": "theirs"}}
		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		Expect(k8sClient.Create(ctx, in(overMTLS(genericInfD()), "taken"))).To(Succeed())
		d := look("taken")
		Expect(meta.FindStatusCondition(d.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonEngineCertConflict))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(d), &appsv1.Deployment{})).NotTo(Succeed())
	})

	// Mutations that turn this red: name the Secret by the deployment's name alone, which may be somebody's already, ask for client auth too, name the certificate after anything but the Service, call it in force before the rollout, report HTTP while an engine still expects TLS, and leave the Certificate behind.
	It("asks for a certificate of the engine's own and reports the transport once every engine has it", func() {
		Expect(k8sClient.Create(ctx, in(genericInfD(), "chat"))).To(Succeed())
		look("chat")
		rollOut("chat")
		d := look("chat")
		Expect(d.Status.EngineTransport).To(Equal(platformv1.EngineTransportHTTP))
		Expect(inForce(d)).To(Equal("none"))

		d.Spec.EngineTransport = platformv1.EngineTransportMTLS
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		d = look("chat")
		Expect(d.Status.EngineTransport).To(Equal(platformv1.EngineTransportMTLS), "an engine that expects TLS may be there already")
		Expect(inForce(d)).To(Equal("False " + infdReasonEngineCertNotReady))
		cert := newCertificate()
		key := types.NamespacedName{Namespace: ns, Name: "chat" + engineTLSSuffix}
		Expect(k8sClient.Get(ctx, key, cert)).To(Succeed())
		Expect(cert.Object["spec"]).To(Equal(map[string]any{
			"secretName": "chat-engine-tls-" + string(d.UID), "dnsNames": []any{"chat.engine-tls.svc"}, "usages": []any{"digital signature", "server auth"},
			"duration": engineCertificateDuration, "privateKey": map[string]any{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Always"},
			"issuerRef": map[string]any{"name": engineIssuer, "kind": "ClusterIssuer", "group": "cert-manager.io"},
		}))
		issued("chat", "True")
		Expect(inForce(look("chat"))).To(Equal("False " + infdReasonEngineTransportRollout))
		rollOut("chat")
		d = look("chat")
		Expect(d.Status.EngineTransport).To(Equal(platformv1.EngineTransportMTLS))
		Expect(inForce(d)).To(Equal("True " + infdReasonEngineTransportInForce))

		issued("chat", "False")
		d = look("chat")
		Expect(inForce(d)).To(Equal("False " + infdReasonEngineCertNotReady))
		Expect(meta.FindStatusCondition(d.Status.Conditions, platformv1.ConditionEngineTransportInForce).Message).To(ContainSubstring("by cert-manager"))
		Expect(d.Status.EngineTransport).To(Equal(platformv1.EngineTransportMTLS), "the engines still expect TLS")

		d.Spec.EngineTransport = platformv1.EngineTransportHTTP
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		d = look("chat")
		Expect(d.Status.EngineTransport).To(Equal(platformv1.EngineTransportMTLS), "the gateway would send a prompt in the clear to an engine that expects TLS")
		Expect(k8sClient.Get(ctx, key, newCertificate())).To(Succeed(), "an engine still serves with it")
		rollOut("chat")
		d = look("chat")
		Expect(d.Status.EngineTransport).To(Equal(platformv1.EngineTransportHTTP))
		Expect(inForce(d)).To(Equal("none"))
		Expect(k8sClient.Get(ctx, key, newCertificate())).NotTo(Succeed())
	})

	// The Deployment counts neither of these, and each can still get a request.
	// Mutations that turn this red: believe the Deployment alone, leave out the endpoints, look only on the way out of TLS or only on the way in, and do not look again.
	DescribeTable("waits for an engine of the earlier transport that can still be reached", func(name, from, to string, left func(name, transport string) func()) {
		Expect(k8sClient.Create(ctx, in(genericInfD(), name))).To(Succeed())
		set := func(transport string) *platformv1.InferenceDeployment {
			GinkgoHelper()
			var d platformv1.InferenceDeployment
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &d)).To(Succeed())
			d.Spec.EngineTransport = transport
			Expect(k8sClient.Update(ctx, &d)).To(Succeed())
			look(name)
			if transport == platformv1.EngineTransportMTLS {
				issued(name, "True")
			}
			rollOut(name)
			return look(name)
		}
		complete := func(d *platformv1.InferenceDeployment, transport string) bool {
			if transport == platformv1.EngineTransportHTTP {
				return d.Status.EngineTransport == platformv1.EngineTransportHTTP
			}
			return strings.HasPrefix(inForce(d), "True")
		}
		began := set(from)
		Expect(complete(began, from)).To(BeTrue(), "%+v", began.Status)

		gone := left(name, from)
		Expect(complete(set(to), to)).To(BeFalse(), "the change is called complete while an engine of the earlier transport is there")
		res, err := r.Reconcile(ctx, reconcile.Request{Namespace: ns, Name: name})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0), "nothing would look again once it is gone")
		gone()
		Expect(complete(look(name), to)).To(BeTrue())
	},
		Entry("out of TLS, a Pod that is terminating", "last-0", platformv1.EngineTransportMTLS, platformv1.EngineTransportHTTP, terminatingEngine),
		Entry("into TLS, a Pod that is terminating", "last-1", platformv1.EngineTransportHTTP, platformv1.EngineTransportMTLS, terminatingEngine),
		Entry("out of TLS, an endpoint whose Pod is gone", "last-2", platformv1.EngineTransportMTLS, platformv1.EngineTransportHTTP, staleEndpoint),
		Entry("into TLS, an endpoint whose Pod is gone", "last-3", platformv1.EngineTransportHTTP, platformv1.EngineTransportMTLS, staleEndpoint),
	)

	// Mutations that turn this red: leave the condition as it was on a refusal, and take the transport off the record there.
	It("does not call the transport in force while it refuses the deployment", func() {
		Expect(k8sClient.Create(ctx, in(overMTLS(genericInfD()), "refusing"))).To(Succeed())
		look("refusing")
		issued("refusing", "True")
		rollOut("refusing")
		Expect(inForce(look("refusing"))).To(Equal("True " + infdReasonEngineTransportInForce))

		r.EngineProxyImage = ""
		d := look("refusing")
		Expect(inForce(d)).To(Equal("False " + infdReasonEngineTLSUnavailable))
		Expect(d.Status.EngineTransport).To(Equal(platformv1.EngineTransportMTLS))

		// Back to HTTP, and refused for a reason that has nothing to do with it.
		d.Spec.EngineTransport = platformv1.EngineTransportHTTP
		Expect(k8sClient.Update(ctx, fetched(d))).To(Succeed())
		d = look("refusing")
		Expect(meta.FindStatusCondition(d.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonModelFetchUnavailable))
		Expect(inForce(d)).To(Equal("none"))
		Expect(d.Status.EngineTransport).To(Equal(platformv1.EngineTransportMTLS), "the engine from before still expects TLS")
	})

	// Mutation that turns this red: put MTLS on record only once its rollout is complete.
	It("keeps TLS on record when a rollout of it is taken back halfway", func() {
		Expect(k8sClient.Create(ctx, in(genericInfD(), "back"))).To(Succeed())
		look("back")
		rollOut("back")
		d := look("back")
		d.Spec.EngineTransport = platformv1.EngineTransportMTLS
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		d = look("back")
		d.Spec.EngineTransport = platformv1.EngineTransportHTTP
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		Expect(d.Status.EngineTransport).To(Equal(platformv1.EngineTransportMTLS), "between the two looks")
		Expect(look("back").Status.EngineTransport).To(Equal(platformv1.EngineTransportMTLS), "an engine that expects TLS may still serve")
		rollOut("back")
		Expect(look("back").Status.EngineTransport).To(Equal(platformv1.EngineTransportHTTP))
	})

	// The record has to be there before the engine, or a write that fails in between leaves an engine nobody knows of.
	// Mutation that turns this red: render first and record afterwards.
	It("renders no engine behind TLS that is not on record", func() {
		Expect(k8sClient.Create(ctx, in(overMTLS(genericInfD()), "unrecorded"))).To(Succeed())
		r.Client = refusedStatus{k8sClient}
		key := types.NamespacedName{Namespace: ns, Name: "unrecorded"}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).To(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, &appsv1.Deployment{})).NotTo(Succeed())
	})

	// Mutation that turns this red: leave the projected Secret's mode or the address's apiVersion to the API server.
	It("is rendered as the API server stores it", func() {
		c := &countedWrites{Client: k8sClient}
		r.Client = c
		for name, infd := range map[string]*platformv1.InferenceDeployment{"generic": genericInfD(), "vllm": engineInfD(platformv1.AdmissionModeOff)} {
			Expect(k8sClient.Create(ctx, in(overMTLS(infd), "stored-"+name))).To(Succeed())
			look("stored-" + name)
			before := newCertificate()
			key := types.NamespacedName{Namespace: ns, Name: "stored-" + name + engineTLSSuffix}
			Expect(k8sClient.Get(ctx, key, before)).To(Succeed())
			c.updates = 0
			look("stored-" + name)
			Expect(c.updates).To(BeZero(), "%s: a second look wrote the Deployment again", name)
			after := newCertificate()
			Expect(k8sClient.Get(ctx, key, after)).To(Succeed())
			Expect(after.GetResourceVersion()).To(Equal(before.GetResourceVersion()))
		}
	})

	// Everyone here may write Certificates and CertificateRequests by RBAC, so what is refused is refused by the policy.
	// Mutations that turn this red: match nothing, drop the kind from the comparison, ask one verb for both kinds, judge the new object alone, and judge an update that changes nothing asked for.
	It("lets only the platform ask the CA for a signature", func() {
		applyManifest(ctx, k8sClient, filepath.Join("..", "..", "config", "engine-mtls", "certificate-writers.yaml"))
		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRole{Name: "certificate-editor",
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{"cert-manager.io"}, Resources: []string{"certificates", "certificaterequests", "issuers"}, Verbs: []string{"*"}}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{Name: "certificate-editor",
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "certificate-editor"},
			Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "system:authenticated"}}})).To(Succeed())
		as := func(user string, groups ...string) client.Client {
			conf := rest.CopyConfig(cfg)
			conf.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: append(groups, "system:authenticated")}
			c, err := client.New(conf, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			return c
		}
		operator := as("system:serviceaccount:gpu-platform-control-plane-system:gpu-platform-control-plane-controller-manager")
		certManager := as("system:serviceaccount:cert-manager:cert-manager")
		admin, editor, tenant := as("root", "system:masters"), as("someone"), as("someone", "tenant:serve-a")

		certificate := func(kind, issuer string) *unstructured.Unstructured {
			u := newCertificate()
			u.SetName("asked")
			u.SetNamespace(ns)
			ref := map[string]any{"name": issuer}
			if kind != "" {
				ref["kind"] = kind
			}
			u.Object["spec"] = map[string]any{"secretName": "asked", "uris": []any{enginetls.GatewayURI}, "usages": []any{"client auth"}, "issuerRef": ref}
			return u
		}
		request := func() *unstructured.Unstructured {
			u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"request": "Y3Ny", "issuerRef": map[string]any{"name": engineIssuer, "kind": "ClusterIssuer"}}}}
			u.SetAPIVersion("cert-manager.io/v1")
			u.SetKind("CertificateRequest")
			u.SetName("asked")
			u.SetNamespace(ns)
			return u
		}
		refusal := MatchError(ContainSubstring("ValidatingAdmissionPolicy 'engine-ca-writers'"))
		create := func(c client.Client, u *unstructured.Unstructured) error { return c.Create(ctx, u, client.DryRunAll) }
		// A policy and a right are in force a moment after they are stored.
		Eventually(func() error { return create(editor, certificate("ClusterIssuer", engineIssuer)) }, "10s", "200ms").Should(refusal)
		Eventually(func() error { return create(operator, certificate("ClusterIssuer", engineIssuer)) }, "10s", "200ms").Should(Succeed())
		Expect(create(admin, certificate("ClusterIssuer", engineIssuer))).To(Succeed())
		Expect(create(admin, request())).To(Succeed())
		Expect(create(certManager, request())).To(Succeed())
		// The way of an annotated Ingress, whose Certificate cert-manager writes.
		Expect(create(certManager, certificate("ClusterIssuer", engineIssuer))).To(refusal)
		Expect(create(operator, request())).To(refusal)
		Expect(create(tenant, certificate("ClusterIssuer", engineIssuer))).To(refusal)
		Expect(create(tenant, request())).To(refusal)
		Expect(create(editor, request())).To(refusal)
		// Another issuer is not this policy's, and an Issuer of the same name in a namespace is another one.
		Expect(create(editor, certificate("ClusterIssuer", "another"))).To(Succeed())
		Expect(create(editor, certificate("Issuer", engineIssuer))).To(Succeed())
		Expect(create(editor, certificate("", engineIssuer))).To(Succeed())

		theirs := certificate("ClusterIssuer", "another")
		theirs.SetName("theirs")
		Expect(editor.Create(ctx, theirs)).To(Succeed())
		Expect(unstructured.SetNestedField(theirs.Object, engineIssuer, "spec", "issuerRef", "name")).To(Succeed())
		Expect(editor.Update(ctx, theirs, client.DryRunAll)).To(refusal)
		ours := certificate("ClusterIssuer", engineIssuer)
		ours.SetName("ours")
		Expect(operator.Create(ctx, ours)).To(Succeed())
		away := ours.DeepCopy()
		Expect(unstructured.SetNestedField(away.Object, "another", "spec", "issuerRef", "name")).To(Succeed())
		Expect(editor.Update(ctx, away, client.DryRunAll)).To(refusal)
		ours.SetFinalizers([]string{"example.com/held"})
		Expect(editor.Update(ctx, ours, client.DryRunAll)).To(Succeed())
	})
})
