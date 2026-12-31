/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"os"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpumeter"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/tracing"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.).
	//
	// This ensures that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	webhookv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/webhook/v1"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/controller"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(platformv1.AddToScheme(scheme))
	utilruntime.Must(kueuev1beta1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	var gpuFault controller.GPUFaultFlags
	gpuFault.Bind(flag.CommandLine)
	var provisionNodeHealth bool
	flag.BoolVar(&provisionNodeHealth, "provision-nodehealth", false,
		"Give every node that advertises nvidia.com/gpu a NodeHealth, so the fault path and the readiness quarantine "+
			"reach it when it joins. Leave off where NodeHealths are written by hand or by a session runner.")
	var enableKServeBackend bool
	flag.BoolVar(&enableKServeBackend, "enable-kserve-backend", false,
		"Render InferenceDeployments with spec.backend KServe as KServe InferenceServices. "+
			"Needs KServe's CRDs on the cluster (docs/18_KSERVE_BACKEND.md pins the version); without the flag such deployments report KServeBackendDisabled.")
	var endpointPickerImage string
	flag.StringVar(&endpointPickerImage, "endpoint-picker-image", "",
		"The llm-d endpoint picker image for InferenceDeployments with endpointSelection Delegated, for a registry mirror or a rollback. "+
			"Empty is the release this operator renders its arguments for, "+controller.DefaultEndpointPickerImage+". "+
			"Changing it rolls every picker, one new beside the old.")
	var endpointPickerVerbosity int
	flag.IntVar(&endpointPickerVerbosity, "endpoint-picker-verbosity", 0,
		"Log level of every endpoint picker. "+
			"At 3 llm-d logs the endpoint it chose for each request, under the gateway's X-Endpoint-Pick-Id, along with about twenty lines per request. "+
			"0 keeps the picker's own level. Changing it rolls every picker.")
	var modelFetchImage string
	flag.StringVar(&modelFetchImage, "model-fetch-image", "",
		"The platform's model downloader (Dockerfile.model-fetch), run as an init container for InferenceDeployments with spec.model.manifestSHA256. "+
			"Pin it by digest: it holds the tenant's object store credential. "+
			"Empty refuses such deployments with ModelFetchUnavailable. Changing it restarts their engines.")
	var engineMTLSIssuer, engineProxyImage string
	flag.StringVar(&engineMTLSIssuer, "engine-mtls-issuer", "",
		"The cert-manager ClusterIssuer that signs the engines' certificates for InferenceDeployments with engineTransport MTLS (config/engine-mtls makes gpuaas-engine-ca). "+
			"Needs cert-manager's CRDs on the cluster and --engine-proxy-image. Empty refuses such deployments with EngineTLSUnavailable.")
	flag.StringVar(&engineProxyImage, "engine-proxy-image", "",
		"The platform's proxy that terminates mutual TLS beside those engines (Dockerfile.engine-proxy). "+
			"Pin it by digest: it holds each engine's private key. Changing it restarts their engines.")
	var engineWeightCacheDir string
	flag.StringVar(&engineWeightCacheDir, "engine-weight-cache-dir", "",
		"Lab profile only. Keep vLLM engines' downloaded weights in a hostPath directory per namespace below this node path, such as "+
			"/var/lib/gpuaas/hf-cache, so a replaced engine Pod on the same node does not download the model again. "+
			"A namespace gets it only when labelled platform.lkhun9311.github.io/engine-weight-cache=hostPath and enforcing no Pod Security level "+
			"or privileged; every other namespace keeps a per-Pod emptyDir, and the Deployment's engine-weight-cache annotation says why. "+
			"Nothing bounds or removes the directories, and turning the flag on or off restarts every engine in an opted-in namespace. "+
			"Empty keeps the emptyDir everywhere.")
	var engineLivenessProbe bool
	flag.BoolVar(&engineLivenessProbe, "engine-liveness-probe", false,
		"Render a liveness probe for every engine an InferenceDeployment names in spec.engine, so the kubelet restarts one that stopped answering. "+
			"It gives up after three unanswered /health calls of 5 s each, 10 s apart, which is 25 to 35 s after an engine froze. "+
			"Off, a frozen engine leaves its Service and is never restarted. Turning the flag on or off restarts every such engine.")
	var gpuMeterLedgerPath, gpuMeterResource string
	var gpuMeterInterval time.Duration
	flag.StringVar(&gpuMeterLedgerPath, "gpu-meter-ledger-path", "",
		"Record the GPU-seconds each tenant's pods hold in a SQLite ledger at this path, read with platformctl gpu-usage. "+
			"Empty turns metering off. "+
			"The path must be writable; without a persistent volume under it the ledger lives only as long as the operator pod.")
	flag.DurationVar(&gpuMeterInterval, "gpu-meter-interval", 15*time.Second,
		"How often the GPU meter lists GPU pods. "+
			"It bounds how long a pod created and deleted between two lists can have run unrecorded, not the precision of a recorded one.")
	flag.StringVar(&gpuMeterResource, "gpu-meter-resource", string(gpumeter.DefaultResource),
		"The extended resource the GPU meter counts. "+
			"A ledger is bound to the resource it was created with and refuses to open with another.")
	var gpuMeterMaxListGap time.Duration
	var gpuMeterExportAddr, gpuMeterExportTokenFile string
	flag.DurationVar(&gpuMeterMaxListGap, "gpu-meter-max-list-gap", 0,
		"The longest pause between two complete lists that the GPU meter still records as unbroken listing. "+
			"A longer pause is left out of the ledger's coverage, and a reader that rates GPU time refuses a window that holds one. "+
			"Zero means four times --gpu-meter-interval.")
	flag.StringVar(&gpuMeterExportAddr, "gpu-meter-export-bind-address", "",
		"Serve the GPU meter's ledger at /gpu-meter/intervals on this address, for the service that rates GPU time. "+
			"Empty turns the export off. It needs --gpu-meter-ledger-path and --gpu-meter-export-token-file.")
	flag.StringVar(&gpuMeterExportTokenFile, "gpu-meter-export-token-file", "",
		"The file holding the bearer token the GPU meter export demands. "+
			"The export names every pod of the tenant asked for, so it is never served without one.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if err := controller.ValidateEngineWeightCacheDir(engineWeightCacheDir); err != nil {
		setupLog.Error(err, "Refusing --engine-weight-cache-dir")
		os.Exit(1)
	}

	// Off unless OTEL_EXPORTER_OTLP_ENDPOINT or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is set (issue #717).
	shutdownTracing, err := tracing.Setup(context.Background(), "gpu-platform-operator", os.Getenv)
	if err != nil {
		setupLog.Error(err, "Failed to set up tracing")
		os.Exit(1)
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled due to its vulnerabilities.
	//
	// More specifically, disabling http/2 will prevent from being vulnerable to the HTTP/2 Stream Cancellation CVE.
	//
	// It also prevents from being vulnerable to the Rapid Reset CVE.
	//
	// For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default-no-webhook/kustomization.yaml'.
	//
	// The Metrics options configure the server.
	//
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.3/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		//
		// These configurations ensure that only authorized users and service accounts can access the metrics endpoint.
		//
		// The RBAC are configured in 'config/rbac/kustomization.yaml'.
		//
		// More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.3/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically generate self-signed certificates.
	//
	// Those certificates serve the metrics server.
	//
	// While convenient for development and testing, this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default-no-webhook/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "4b07920a.lkhun9311.github.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily when the Manager ends.
		//
		// This requires the binary to immediately end when the Manager is stopped, otherwise, this setting is unsafe.
		//
		// Setting this significantly speeds up voluntary leader transitions.
		//
		// The new leader don't have to wait LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after the manager stops.
		//
		// So it would be fine to enable this option.
		//
		// However, you might do (or intend to do) some operation such as perform cleanups after the manager stops.
		//
		// In that case its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	gpuFaultConfig, err := gpuFault.Setup(mgr)
	if err != nil {
		setupLog.Error(err, "Failed to set up the GPU fault path")
		os.Exit(1)
	}
	if err := (&controller.NodeHealthReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		GPUFault: gpuFaultConfig,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "nodehealth")
		os.Exit(1)
	}
	if provisionNodeHealth {
		if err := (&controller.NodeHealthProvisioner{
			Client:    mgr.GetClient(),
			Scheme:    mgr.GetScheme(),
			APIReader: mgr.GetAPIReader(),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create controller", "controller", "nodehealth-provisioner")
			os.Exit(1)
		}
	}
	// The serving and quota reconcilers write through a traced client, so each create or update is a child span of its reconcile (issue #717).
	if err := (&controller.GPUQuotaPolicyReconciler{
		Client: tracing.Client(mgr.GetClient(), nil),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "gpuquotapolicy")
		os.Exit(1)
	}
	if err := (&controller.WorkloadRunReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "workloadrun")
		os.Exit(1)
	}
	// A missing KServe CRD is refused here by name, because a watch on it would otherwise stall the manager's start with no word of why.
	if enableKServeBackend {
		gvk := controller.InferenceServiceGVK
		if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
			setupLog.Error(err, "--enable-kserve-backend is set and the cluster does not serve KServe's InferenceService", "gvk", gvk.String())
			os.Exit(1)
		}
	}
	// The same for cert-manager's kind, and one flag without the other would refuse every deployment that asks for mutual TLS.
	if (engineMTLSIssuer == "") != (engineProxyImage == "") {
		setupLog.Error(nil, "--engine-mtls-issuer and --engine-proxy-image are set together or not at all")
		os.Exit(1)
	}
	if engineMTLSIssuer != "" {
		gvk := controller.CertificateGVK
		if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
			setupLog.Error(err, "--engine-mtls-issuer is set and the cluster does not serve cert-manager's Certificate", "gvk", gvk.String())
			os.Exit(1)
		}
	}
	if err := (&controller.InferenceDeploymentReconciler{
		Client:        tracing.Client(mgr.GetClient(), nil),
		Scheme:        mgr.GetScheme(),
		APIReader:     mgr.GetAPIReader(),
		KServeEnabled: enableKServeBackend,

		ModelFetchImage:      modelFetchImage,
		EngineMTLSIssuer:     engineMTLSIssuer,
		EngineProxyImage:     engineProxyImage,
		EngineWeightCacheDir: engineWeightCacheDir,
		EngineLivenessProbe:  engineLivenessProbe,
		EndpointPickerImage:  endpointPickerImage,

		EndpointPickerVerbosity: endpointPickerVerbosity,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "inferencedeployment")
		os.Exit(1)
	}
	if err := (&controller.MLTrainingJobReconciler{
		Client:    mgr.GetClient(),
		Scheme:    mgr.GetScheme(),
		APIReader: mgr.GetAPIReader(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "mltrainingjob")
		os.Exit(1)
	}
	// The webhook is registered only when a certificate was supplied, because the manager cannot serve TLS
	// without one and would fail to start.
	//
	// Its failurePolicy is Fail, so a cluster that has the ValidatingWebhookConfiguration installed but no
	// running webhook rejects every MLTrainingJob write.
	// That is the correct direction for this rule: it exists to stop writes that are silently ignored, and
	// a rule that disappears when the server is down would go missing exactly when the cluster is least
	// healthy.
	if len(webhookCertPath) > 0 {
		if err := webhookv1.SetupMLTrainingJobWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "mltrainingjob")
			os.Exit(1)
		}
		// The Pod guard is what makes the tenant GPU budget a boundary rather than a convention.
		// Without it a Pod created directly, with a device request and no queue, is admitted by nobody and
		// counted by nobody — demonstrated on this cluster before the guard existed.
		if err := webhookv1.SetupGPUPodWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "gpupod")
			os.Exit(1)
		}
		// Refusing the Pod is too late: Kueue admits a Job by looking at the Job, and a Job whose Pods are
		// rejected keeps its admission and holds quota while running nothing.
		if err := webhookv1.SetupGPUJobWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "gpujob")
			os.Exit(1)
		}
	} else {
		setupLog.Info("No webhook certificate supplied; MLTrainingJob admission validation is NOT running, " +
			"and neither is the GPU quota guard — a Pod can take a device without passing through a queue")
	}
	var gpuMeterStore *gpumeter.Store
	if gpuMeterLedgerPath != "" {
		if gpuMeterInterval <= 0 {
			setupLog.Error(nil, "Refusing --gpu-meter-interval: it must be positive", "interval", gpuMeterInterval)
			os.Exit(1)
		}
		if err := gpumeter.ValidateResource(corev1.ResourceName(gpuMeterResource)); err != nil {
			setupLog.Error(err, "Refusing --gpu-meter-resource")
			os.Exit(1)
		}
		// The schema is created inside one write transaction, so a second replica opening a fresh shared file waits
		// for the first instead of failing.
		// Only the schema is written before leadership; intervals are written by the elected replica alone.
		gpuMeterStore, err = gpumeter.Open(gpuMeterLedgerPath, corev1.ResourceName(gpuMeterResource))
		if err != nil {
			setupLog.Error(err, "Failed to open the GPU meter ledger")
			os.Exit(1)
		}
		if gpuMeterMaxListGap < 0 {
			setupLog.Error(nil, "Refusing --gpu-meter-max-list-gap: it must not be negative", "gap", gpuMeterMaxListGap)
			os.Exit(1)
		}
		if gpuMeterMaxListGap == 0 {
			gpuMeterMaxListGap = 4 * gpuMeterInterval
		}
		// A gap shorter than the interval would break the coverage between every two lists of a healthy meter.
		if gpuMeterMaxListGap < gpuMeterInterval {
			setupLog.Error(nil, "Refusing --gpu-meter-max-list-gap: it is shorter than --gpu-meter-interval",
				"gap", gpuMeterMaxListGap, "interval", gpuMeterInterval)
			os.Exit(1)
		}
		if err := gpuMeterStore.SetMaxListGap(gpuMeterMaxListGap); err != nil {
			setupLog.Error(err, "Refusing --gpu-meter-max-list-gap")
			os.Exit(1)
		}
		if gpuMeterExportAddr != "" {
			// Refused before the manager starts, so an export without a token never listens at all.
			handler, err := gpumeter.RequireBearerTokenFile(gpuMeterExportTokenFile, gpumeter.ExportHandler(gpuMeterStore))
			if err != nil {
				setupLog.Error(err, "Refusing --gpu-meter-export-bind-address")
				os.Exit(1)
			}
			if err := mgr.Add(&gpumeter.ExportServer{Addr: gpuMeterExportAddr, Handler: handler}); err != nil {
				setupLog.Error(err, "Failed to add the GPU meter export")
				os.Exit(1)
			}
		}
		// The API reader, because the role lists pods but cannot watch them, and a cached read would start an informer.
		if err := mgr.Add(&gpumeter.Meter{
			Reader:   mgr.GetAPIReader(),
			Store:    gpuMeterStore,
			Interval: gpuMeterInterval,
			Clock:    clock.RealClock{},
		}); err != nil {
			setupLog.Error(err, "Failed to add the GPU meter")
			os.Exit(1)
		}
	}
	if gpuMeterLedgerPath == "" && gpuMeterExportAddr != "" {
		setupLog.Error(nil, "Refusing --gpu-meter-export-bind-address: there is no ledger to serve without --gpu-meter-ledger-path")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	runErr := mgr.Start(ctrl.SetupSignalHandler())
	// Flushed before exiting, because os.Exit skips defers and the last batch of spans is the one around a shutdown.
	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := shutdownTracing(flushCtx); err != nil {
		setupLog.Error(err, "Failed to flush traces")
	}
	cancel()
	if gpuMeterStore != nil {
		if err := gpuMeterStore.Close(); err != nil {
			setupLog.Error(err, "Failed to close the GPU meter ledger")
		}
	}
	if runErr != nil {
		setupLog.Error(runErr, "Failed to run manager")
		os.Exit(1)
	}
}
