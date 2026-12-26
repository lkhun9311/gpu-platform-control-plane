package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
)

// Mutual TLS between the gateway and an engine is a proxy of the platform's beside the engine.
// docs/superpowers/specs/2026-12-26-gateway-engine-mtls-design.md says why it is not the engine's own TLS.
const (
	// engineProxyName is the sidecar's container name, and only this controller renders one of this name.
	engineProxyName = "engine-proxy"

	engineTLSVolume = "engine-tls"
	engineTLSDir    = "/etc/engine-tls"

	// engineTLSSuffix names the Certificate after the deployment, and begins the name of its Secret.
	engineTLSSuffix = "-engine-tls"

	// engineTransportAnnotation marks a Pod whose engine is behind the proxy, for the readers that have to choose a port.
	engineTransportAnnotation = "platform.lkhun9311.github.io/engine-transport"

	// engineLoopbackArg keeps the engine off the Pod's address.
	// The proxy holds the serving port there, so an engine that listens on every address anyway fails to start and is not reachable without a certificate.
	engineLoopbackArg = "--host=127.0.0.1"

	infdReasonEngineTLSUnavailable     = "EngineTLSUnavailable"
	infdReasonEngineTLSUnsupported     = "EngineTLSUnsupported"
	infdReasonEngineCertConflict       = "EngineCertificateConflict"
	infdReasonEngineCertNotReady       = "EngineCertificateNotReady"
	infdReasonEngineTransportRollout   = "EngineTransportRolloutInProgress"
	infdReasonEngineTransportInForce   = "MTLSInForce"
	certificateReady                   = "Ready"
	engineCertificateDuration          = "2160h0m0s"
	engineCertificateIssuerClusterKind = "ClusterIssuer"
)

// CertificateGVK is cert-manager's Certificate, handled unstructured so its Go module does not decide this one's versions.
var CertificateGVK = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}

// engineTransportPoll is how soon a change of transport is looked at again.
// A Pod that has finished terminating changes nothing on the Deployment, so no watch says so.
const engineTransportPoll = 2 * time.Second

// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=list
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;patch;delete

func newCertificate() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(CertificateGVK)
	return u
}

func mtlsRequested(infd *platformv1.InferenceDeployment) bool {
	return infd.Spec.EngineTransport == platformv1.EngineTransportMTLS
}

func engineCertificateKey(infd *platformv1.InferenceDeployment) types.NamespacedName {
	return types.NamespacedName{Namespace: infd.Namespace, Name: infd.Name + engineTLSSuffix}
}

// engineSecretName is the Secret cert-manager writes the engine's certificate to.
//
// cert-manager writes over a Secret that is already there, whoever made it, and this controller may not read Secrets to see that one is.
// The deployment's UID keeps the name from being anybody else's.
func engineSecretName(infd *platformv1.InferenceDeployment) string {
	return infd.Name + engineTLSSuffix + "-" + string(infd.UID)
}

// prepareEngineTLS asks for the engine's certificate, or refuses a deployment that wants mutual TLS and cannot have it.
//
// It runs before either backend renders, so a deployment that asked for TLS never gets an engine that answers without it.
func (r *InferenceDeploymentReconciler) prepareEngineTLS(ctx context.Context, infd *platformv1.InferenceDeployment, svcConflict bool) (ctrl.Result, bool, error) {
	if !mtlsRequested(infd) {
		return ctrl.Result{}, false, nil
	}
	reason, message := r.engineTLSBlocked(infd)
	if reason == "" {
		_, conflict, err := syncOwnedChild(ctx, r.Client, r.apiReader(), r.Scheme, infd, engineCertificateKey(infd), true,
			newCertificate, func(u *unstructured.Unstructured, _ bool) { r.mutateCertificate(infd, u) })
		if err != nil {
			return ctrl.Result{}, true, fmt.Errorf("sync certificate %s: %w", engineCertificateKey(infd), err)
		}
		if !conflict {
			// Written before the first engine that expects TLS exists, so it is on record however soon the spec turns back.
			return ctrl.Result{}, false, r.updateStatus(ctx, infd, func(st *platformv1.InferenceDeploymentStatus) {
				st.EngineTransport = platformv1.EngineTransportMTLS
			})
		}
		reason, message = infdReasonEngineCertConflict, "a Certificate named "+engineCertificateKey(infd).Name+" is not owned by this InferenceDeployment"
	}
	// A refusal must not keep a tenant from giving engines up.
	if err := r.shrinkRefused(ctx, infd); err != nil {
		return ctrl.Result{}, true, err
	}
	res, err := r.refuse(ctx, infd, svcConflict, reason, message)
	return res, true, err
}

// engineTLSBlocked names what keeps mutual TLS from being rendered, or returns an empty reason.
func (r *InferenceDeploymentReconciler) engineTLSBlocked(infd *platformv1.InferenceDeployment) (reason, message string) {
	switch {
	case r.EngineMTLSIssuer == "" || r.EngineProxyImage == "":
		return infdReasonEngineTLSUnavailable, "spec.engineTransport MTLS needs an operator started with --engine-mtls-issuer and --engine-proxy-image, and nothing is rendered without them"
	// The CRD refuses these first; an object admitted before its rules must not get a plain engine.
	case kserveBackend(infd), infd.Spec.EndpointSelection == platformv1.EndpointSelectionDelegated, servingPort(infd) == enginetls.OpsPort:
		return infdReasonEngineTLSUnsupported, "spec.engineTransport MTLS does not work with backend KServe, endpointSelection Delegated or port 18081"
	}
	return "", ""
}

// mutateCertificate sets the fields this controller manages, each by itself so that a default cert-manager adds beside them is not written away.
func (r *InferenceDeploymentReconciler) mutateCertificate(infd *platformv1.InferenceDeployment, u *unstructured.Unstructured) {
	labels := u.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, infdLabels(infd))
	u.SetLabels(labels)
	for _, f := range []struct {
		value any
		path  []string
	}{
		{engineSecretName(infd), []string{"secretName"}},
		// The host the gateway dials, and the only name in the certificate, so it is good for no other deployment and no other tenant.
		{[]any{engineHost(infd)}, []string{"dnsNames"}},
		// Not client auth: an engine's certificate must not open another engine.
		{[]any{"digital signature", "server auth"}, []string{"usages"}},
		{engineCertificateDuration, []string{"duration"}},
		{"ECDSA", []string{"privateKey", "algorithm"}},
		{int64(256), []string{"privateKey", "size"}},
		// Before cert-manager v1.18 the default kept one key for good.
		{"Always", []string{"privateKey", "rotationPolicy"}},
		{r.EngineMTLSIssuer, []string{"issuerRef", "name"}},
		{engineCertificateIssuerClusterKind, []string{"issuerRef", "kind"}},
		{CertificateGVK.Group, []string{"issuerRef", "group"}},
	} {
		// It fails only when a parent is not a map, which the CRD's schema rules out.
		_ = unstructured.SetNestedField(u.Object, f.value, append([]string{"spec"}, f.path...)...)
	}
}

// engineHost is the name the gateway reaches the deployment by; internal/gateway/router.go builds the same one.
func engineHost(infd *platformv1.InferenceDeployment) string {
	return infd.Name + "." + infd.Namespace + ".svc"
}

// setEngineTLS puts the proxy in front of the engine of a Pod template that was just rendered, or takes back one an earlier rendering put there.
func (r *InferenceDeploymentReconciler) setEngineTLS(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment) {
	tmpl := &dep.Spec.Template
	pod := &tmpl.Spec
	pod.InitContainers = slices.DeleteFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == engineProxyName })
	pod.Volumes = slices.DeleteFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == engineTLSVolume })
	delete(tmpl.Annotations, engineTransportAnnotation)
	// Stored as absent, so an empty list would differ from the stored copy on every look.
	if len(pod.InitContainers) == 0 {
		pod.InitContainers = nil
	}
	if len(pod.Volumes) == 0 {
		pod.Volumes = nil
	}
	if len(tmpl.Annotations) == 0 {
		tmpl.Annotations = nil
	}
	if !mtlsRequested(infd) {
		return
	}
	if tmpl.Annotations == nil {
		tmpl.Annotations = map[string]string{}
	}
	tmpl.Annotations[engineTransportAnnotation] = platformv1.EngineTransportMTLS

	engine := &pod.Containers[0]
	engine.Args = append(slices.Clone(engine.Args), engineLoopbackArg)
	if _, rendered := tmpl.Annotations[renderedEngineAnnotation]; rendered {
		// The annotation promises the full argument list.
		full, _ := json.Marshal(renderedEngine{Image: engine.Image, Args: engine.Args})
		tmpl.Annotations[renderedEngineAnnotation] = string(full)
	}
	// The kubelet has no client certificate, so it asks the proxy's own port, which passes the question on to the engine.
	for _, p := range []*corev1.Probe{engine.StartupProbe, engine.ReadinessProbe, engine.LivenessProbe} {
		if p != nil && p.HTTPGet != nil {
			p.HTTPGet.Port = intstr.FromInt32(enginetls.OpsPort)
		}
	}
	probe := func(path string, period int32) *corev1.Probe {
		return &corev1.Probe{PeriodSeconds: period, HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromInt32(enginetls.OpsPort)}}
	}
	startup := probe("/live", 1)
	startup.FailureThreshold = 30
	pod.InitContainers = append(pod.InitContainers, corev1.Container{
		Name:  engineProxyName,
		Image: r.EngineProxyImage,
		// A sidecar: the engine starts only once the proxy holds the port, and the proxy stops only once the engine has, so a draining engine's streams keep their way out.
		RestartPolicy: new(corev1.ContainerRestartPolicyAlways),
		Args:          []string{fmt.Sprintf("--port=%d", servingPort(infd)), "--tls-dir=" + engineTLSDir},
		Env: []corev1.EnvVar{{Name: "POD_IP", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "status.podIP"}}}},
		// Mounted here and not into the engine, whose image is the tenant's choice.
		VolumeMounts:   []corev1.VolumeMount{{Name: engineTLSVolume, MountPath: engineTLSDir, ReadOnly: true}},
		StartupProbe:   startup,
		ReadinessProbe: probe("/ready", 5),
		// It copies bytes and keeps none, so these bound a fault and are not a measured footprint.
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true), RunAsNonRoot: new(true),
			Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	})
	// Required and not optional: without the certificate the Pod waits, and no engine answers.
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: engineTLSVolume, Secret: &corev1.SecretVolumeSource{
		SecretName: engineSecretName(infd), DefaultMode: new(int32(0o644))}})
}

// engineMetricsPort is where one engine Pod's metrics are read, by what that Pod runs with and not by what the spec asks for.
func engineMetricsPort(infd *platformv1.InferenceDeployment, pod *corev1.Pod) int32 {
	if pod.Annotations[engineTransportAnnotation] == platformv1.EngineTransportMTLS {
		return enginetls.OpsPort
	}
	return servingPort(infd)
}

// reportEngineTransport takes MTLS off the record once no engine expects it, and says for a deployment that asks for it whether every engine has it.
// It returns when to look again, or zero when nothing is left to wait for.
//
// The gateway uses TLS while either the spec or the record says MTLS, so neither direction of a change sends a prompt in the clear to an engine that expects TLS.
func (r *InferenceDeploymentReconciler) reportEngineTransport(ctx context.Context, infd *platformv1.InferenceDeployment, dep *appsv1.Deployment, st *platformv1.InferenceDeploymentStatus) (time.Duration, error) {
	settled := engineTransportSettled(infd, dep)
	// The Pods are looked at only while a change can be under way, so a deployment that never had TLS costs no reads.
	if settled && (mtlsRequested(infd) || st.EngineTransport == platformv1.EngineTransportMTLS) {
		var err error
		if settled, err = r.enginesHaveTransport(ctx, infd); err != nil {
			return 0, err
		}
	}
	var again time.Duration
	if !settled {
		again = engineTransportPoll
	}
	if !mtlsRequested(infd) {
		setEngineTransportCondition(st, infd, metav1.Condition{})
		if !settled {
			if st.EngineTransport != platformv1.EngineTransportMTLS {
				again = 0
			}
			return again, nil
		}
		st.EngineTransport = platformv1.EngineTransportHTTP
		if r.EngineMTLSIssuer == "" {
			return 0, nil
		}
		// Only now that no engine uses it: cert-manager stops renewing, and leaves the Secret it wrote.
		_, err := deleteOwnedChild(ctx, r.Client, r.Scheme, infd, engineCertificateKey(infd), newCertificate())
		return 0, err
	}
	cond := metav1.Condition{Type: platformv1.ConditionEngineTransportInForce, Status: metav1.ConditionFalse,
		Reason: infdReasonEngineTransportRollout, Message: "not every serving engine is behind mutual TLS yet, and the gateway sends nothing in the clear meanwhile",
		ObservedGeneration: infd.Generation}
	if settled {
		cond.Status, cond.Reason, cond.Message = metav1.ConditionTrue, infdReasonEngineTransportInForce, "every serving engine accepts only the gateway's certificate"
	}
	cert := newCertificate()
	// The cache may not have seen the one this very reconcile created, which then reads as one nobody has looked at.
	if err := r.Get(ctx, engineCertificateKey(infd), cert); client.IgnoreNotFound(err) != nil {
		return 0, fmt.Errorf("get certificate %s: %w", engineCertificateKey(infd), err)
	}
	// It outranks the rollout, because it is what the rollout waits for, and what will end a running engine's service when a renewal fails.
	if ok, why := certificateIsReady(cert); !ok {
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, infdReasonEngineCertNotReady, "Certificate "+engineCertificateKey(infd).Name+": "+why
	}
	setEngineTransportCondition(st, infd, cond)
	return again, nil
}

// setEngineTransportCondition writes the condition, or removes it when the spec does not ask for MTLS.
func setEngineTransportCondition(st *platformv1.InferenceDeploymentStatus, infd *platformv1.InferenceDeployment, cond metav1.Condition) {
	if !mtlsRequested(infd) {
		meta.RemoveStatusCondition(&st.Conditions, platformv1.ConditionEngineTransportInForce)
		return
	}
	meta.SetStatusCondition(&st.Conditions, cond)
}

// sooner is the earlier of two waits, where zero is none.
func sooner(a, b time.Duration) time.Duration {
	if a == 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

// enginesHaveTransport reports whether every engine that can still be reached has the transport the spec asks for.
//
// The Deployment's counts leave out a Pod that is terminating, and before Kubernetes reports those apart nothing in its status says that one is there.
// Such a Pod goes on answering through its drain, and a node can lead a connection to it for a while after its endpoint is gone.
// So a change is complete only when the last Pod of the earlier transport is gone, and no endpoint of the Service is of a Pod that is not known here.
// The endpoints are read first: a Pod that appears in them is then in the list of Pods read after it, or gone.
func (r *InferenceDeploymentReconciler) enginesHaveTransport(ctx context.Context, infd *platformv1.InferenceDeployment) (bool, error) {
	var endpoints discoveryv1.EndpointSliceList
	if err := r.apiReader().List(ctx, &endpoints, client.InNamespace(infd.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: infd.Name}); err != nil {
		return false, fmt.Errorf("list the endpointslices of %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	var pods corev1.PodList
	if err := r.apiReader().List(ctx, &pods, client.InNamespace(infd.Namespace),
		client.MatchingLabels{instanceLabel: infd.Name, appNameLabel: infdLabels(infd)[appNameLabel]}); err != nil {
		return false, fmt.Errorf("list the engine pods of %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	known := map[types.UID]bool{}
	for i := range pods.Items {
		p := &pods.Items[i]
		// One whose containers have all ended listens nowhere.
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if (p.Annotations[engineTransportAnnotation] == platformv1.EngineTransportMTLS) != mtlsRequested(infd) {
			return false, nil
		}
		known[p.UID] = true
	}
	for i := range endpoints.Items {
		for _, e := range endpoints.Items[i].Endpoints {
			if e.TargetRef == nil || !known[e.TargetRef.UID] {
				return false, nil
			}
		}
	}
	return true, nil
}

// engineTransportSettled reports whether the Deployment has rolled the template with the transport the spec asks for out to every replica.
func engineTransportSettled(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment) bool {
	rendered := dep.Spec.Template.Annotations[engineTransportAnnotation] == platformv1.EngineTransportMTLS
	want, s := replicaTarget(infd, dep), dep.Status
	return rendered == mtlsRequested(infd) && s.ObservedGeneration >= dep.Generation &&
		s.Replicas == want && s.UpdatedReplicas == want && s.ReadyReplicas == want && (s.TerminatingReplicas == nil || *s.TerminatingReplicas == 0)
}

// certificateIsReady reads cert-manager's Ready condition, and what it says while the certificate is not.
func certificateIsReady(u *unstructured.Unstructured) (bool, string) {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != certificateReady {
			continue
		}
		return m["status"] == string(metav1.ConditionTrue), fmt.Sprintf("%v: %v", m["reason"], m["message"])
	}
	return false, "cert-manager has not looked at it yet"
}
