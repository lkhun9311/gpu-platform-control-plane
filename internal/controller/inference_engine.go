package controller

import (
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/engineargs"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

const (
	// admissionAnnotation records on the Pod template which admission its arguments were rendered for.
	// The status gate reads it to tell a capped template from an uncapped one without parsing arguments.
	admissionAnnotation = "platform.lkhun9311.github.io/admission"

	// renderedGenerationAnnotation records on the Deployment which InferenceDeployment generation it was last rendered for.
	// Writing it on every new generation forces an Update, which a stale cached Deployment loses on its resourceVersion.
	// Without it, a cache still holding an older capped Deployment could make a turn from Off back to HoldCap look already rolled out.
	// It lives on the Deployment's metadata, not the template, so a change that does not touch the engine does not restart it.
	renderedGenerationAnnotation = "platform.lkhun9311.github.io/rendered-generation"

	// renderedEngineAnnotation records on the Pod template the image and the full argument list the engine was rendered with, as JSON.
	// It is on the template so every Pod carries the engine it runs, and a benchmark row read off a Pod is traced to its flags without knowing the profile table.
	// It changes only when the container's image or args change, which restart the engine anyway.
	renderedEngineAnnotation = "platform.lkhun9311.github.io/rendered-engine"

	// exclusiveGPULabel marks a node whose GPUs are not shared; see the node groups in infra/aws/cluster/eks.tf.
	exclusiveGPULabel = "platform.lkhun9311.github.io/gpu"
)

// renderedEngine is the value of renderedEngineAnnotation.
type renderedEngine struct {
	Image string   `json:"image"`
	Args  []string `json:"args"`
}

// vllmProfile is one measured engine configuration.
type vllmProfile struct {
	// args are the measured settings, in the order config/vllm/deployment.yaml and the pilot render them.
	// The pilot's step-logging scheduler and iteration-detail logging are absent: they only instrumented the run, and its unprotected arm carried them too.
	args []string
	// instanceTypes are the nodes the profile was measured on, so a cluster with other GPUs cannot run it under its name.
	instanceTypes []string
}

// measuredA10GArgs are the admission study's engine settings, shared by every v0.27.1 profile.
// cachingArg and batchedArg are the settings the other profiles change, kept apart so they cannot drift in anything else.
func measuredA10GArgs(cachingArg, batchedArg string) []string {
	return []string{
		"--dtype=half",
		"--max-model-len=16384",
		"--max-num-seqs=64",
		"--gpu-memory-utilization=0.90",
		cachingArg,
		batchedArg,
		"--scheduling-policy=priority",
		"--no-async-scheduling",
	}
}

// measuredBatchedArg is 512, not the base manifest's 2048: the pilot replaced it (PP_BUDGET), and the measurement is the pilot's.
const measuredBatchedArg = "--max-num-batched-tokens=512"

// The engine's host memory, set on the container so a namespace LimitRange never fills it in.
// Left unset, the tenant bundle's default of 4 GiB (config/tenants) became vLLM's whole host memory, /dev/shm included.
// These are g5.xlarge-sized defaults for the smallest one-A10G g5 node.
// The request stays below the limit so the node's own daemons still schedule beside it.
// The InferenceDeployment API has no resources field, so a user cannot override them yet.
// A node other than g5.xlarge needs these values changed.
// Neither figure is a measured vLLM footprint.
// The EKS contract run records the engine's peak memory and node allocatable memory to measure the headroom.
var (
	engineMemoryRequest = resource.MustParse("8Gi")
	engineMemoryLimit   = resource.MustParse("14Gi")
)

// a10gInstanceTypes are the g5 sizes that carry exactly one A10G; the measured sessions ran on g5.xlarge.
var a10gInstanceTypes = []string{"g5.xlarge", "g5.2xlarge", "g5.4xlarge", "g5.8xlarge", "g5.16xlarge"}

var vllmProfiles = map[string]vllmProfile{
	platformv1.VLLMProfileV0271A10G: {
		args:          measuredA10GArgs("--no-enable-prefix-caching", measuredBatchedArg),
		instanceTypes: a10gInstanceTypes,
	},
	// The routing study needs engines that keep shared prefixes, so caching is on and nothing else moves.
	// The CRD refuses HoldCap on this profile, because HoldCap was measured with caching off.
	platformv1.VLLMProfileV0271A10GPrefixCache: {
		args:          measuredA10GArgs("--enable-prefix-caching", measuredBatchedArg),
		instanceTypes: a10gInstanceTypes,
	},
	// The routing 2x2 study crosses the routing policy with the engine's prefill step, so only the step budget moves.
	// 2048 is the base manifest's value, which the pilot's 512 replaced; no A10G engine here has been measured with it.
	// The CRD refuses HoldCap on this profile, as on the prefix-cache one, because HoldCap requires v0.27.1-a10g.
	platformv1.VLLMProfileV0271A10GPrefixCacheMBT2048: {
		args:          measuredA10GArgs("--enable-prefix-caching", "--max-num-batched-tokens=2048"),
		instanceTypes: a10gInstanceTypes,
	},
}

// experimentalReleases are the reviewed rows, rendered by internal/engineargs so a docker engine renders the same list.
// The CRD enum on experimental.release and TestEveryReleaseInTheCRDHasAReviewedRow keep them equal.
var experimentalReleases = engineargs.Releases()

// engineProfile resolves the spec's engine to a rendering, or reports false for any combination nobody reviewed.
// The CRD refuses each such combination first; refusing here as well means a CRD that drifts from the table renders nothing rather than guessed flags.
func engineProfile(infd *platformv1.InferenceDeployment) (vllmProfile, bool) {
	v := infd.Spec.Engine.VLLM
	// Triton's rendering is mutateTritonDeployment's.
	if v == nil {
		return vllmProfile{}, false
	}
	// HoldCap was measured on one profile only, so the cap is never rendered onto another.
	if holdCapRequested(infd) && v.Profile != platformv1.VLLMProfileV0271A10G {
		return vllmProfile{}, false
	}
	if v.Profile != platformv1.VLLMProfileExperimentalA10G {
		if v.Experimental != nil {
			return vllmProfile{}, false
		}
		p, ok := vllmProfiles[v.Profile]
		return p, ok
	}
	if v.Experimental == nil {
		return vllmProfile{}, false
	}
	rel, ok := experimentalReleases[v.Experimental.Release]
	if !ok || !strings.HasSuffix(infd.Spec.Image, "@"+rel.Digest) {
		return vllmProfile{}, false
	}
	var async bool
	switch v.Experimental.AsyncScheduling {
	case platformv1.AsyncSchedulingEnabled:
		async = true
	case platformv1.AsyncSchedulingDisabled:
	default:
		return vllmProfile{}, false
	}
	// engineargs puts the async flag last, where the validated profiles put --no-async-scheduling.
	args, err := engineargs.ProfileArgs(v.Experimental.Release, async)
	if err != nil {
		return vllmProfile{}, false
	}
	return vllmProfile{args: args, instanceTypes: a10gInstanceTypes}, true
}

// holdCapRequested reports whether the spec asks for HoldCap.
func holdCapRequested(infd *platformv1.InferenceDeployment) bool {
	return infd.Spec.Admission != nil && infd.Spec.Admission.Mode == platformv1.AdmissionModeHoldCap
}

// vllmArgs renders the engine's command line: the model, the profile, the routing names and the pinned revision.
// The CEL rule on the spec guarantees the hf:// form of an address the engine reads itself, so the prefix is only removed here.
func vllmArgs(infd *platformv1.InferenceDeployment, p vllmProfile) []string {
	revision := infd.Spec.Engine.VLLM.ModelRevision
	if fetchesModel(infd) {
		// A directory has no revision: its files were held to the manifest before the engine started.
		revision = ""
	}
	// An engine that drains is one that is stopped while others serve, so it must also finish what the drain left running.
	// Any other engine keeps the arguments it was measured with.
	var shutdown int32
	if drainSeconds(infd) > 0 {
		shutdown = engineShutdownSeconds
	}
	return engineargs.Command(p.args, engineargs.Deployment{
		Model:           strings.TrimPrefix(enginePath(infd), "hf://"),
		Port:            servingPort(infd),
		ServedName:      infd.Spec.Model.Name,
		Revision:        revision,
		HoldCap:         holdCapRequested(infd),
		ShutdownTimeout: shutdown,
	})
}

// admissionLabel is the annotation value for the rendered template, decided by the same test that decided the cap.
func admissionLabel(infd *platformv1.InferenceDeployment) string {
	if holdCapRequested(infd) {
		return platformv1.AdmissionModeHoldCap
	}
	return platformv1.AdmissionModeOff
}

// engineStrategy is the Deployment strategy for spec.engine.rollout.
// Recreate is the default, so a capped and an uncapped engine never serve behind the Service at the same time.
// Surge adds one engine before it removes one and never goes below the replicas asked for, so an engine that is never Ready replaces nothing.
// With capacityPolicy ReplaceOne it removes one engine before it adds one, so an engine that is never Ready leaves one fewer.
// HoldCap and KServe render Recreate whatever rollout says.
// The CRD refuses Surge with either, and an object admitted before those rules must not lose the cap's one-engine guarantee or hand KServe a strategy nobody reviewed.
func engineStrategy(infd *platformv1.InferenceDeployment) appsv1.DeploymentStrategy {
	if infd.Spec.Engine.Rollout != platformv1.EngineRolloutSurge || holdCapRequested(infd) || infd.Spec.Backend == platformv1.BackendKServe {
		return appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
	}
	surge, unavailable := intstr.FromInt32(1), intstr.FromInt32(0)
	// The owner's choice, made in advance: the Deployment controller then stops one engine before it starts the next, whether or not there is room.
	// The CRD refuses it with one replica, where the one stopped would be the only one serving.
	if infd.Spec.Engine.CapacityPolicy == platformv1.CapacityPolicyReplaceOne {
		surge, unavailable = unavailable, surge
	}
	return appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: &surge, MaxUnavailable: &unavailable}}
}

// mutateEngineDeployment renders the pinned engine onto the Deployment.
// It returns false for a combination with no rendering, which the CRD's enums and CEL rules make unreachable and the parity tests keep so.
// cache says where the engine keeps downloaded weights; its zero value is the per-Pod emptyDir.
func mutateEngineDeployment(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment, cache engineCache) bool {
	if tritonRequested(infd) {
		return mutateTritonDeployment(infd, dep, cache)
	}
	p, ok := engineProfile(infd)
	if !ok {
		return false
	}
	clearTritonResidue(dep)
	if dep.Annotations == nil {
		dep.Annotations = map[string]string{}
	}
	dep.Annotations[renderedGenerationAnnotation] = strconv.FormatInt(infd.Generation, 10)
	dep.Annotations[weightCacheAnnotation] = cache.describe()
	dep.Spec.Strategy = engineStrategy(infd)
	if dep.Spec.Template.Annotations == nil {
		dep.Spec.Template.Annotations = map[string]string{}
	}
	dep.Spec.Template.Annotations[admissionAnnotation] = admissionLabel(infd)
	args := vllmArgs(infd, p)
	// A struct of strings cannot fail to marshal, so the error carries nothing.
	rendered, _ := json.Marshal(renderedEngine{Image: infd.Spec.Image, Args: args})
	dep.Spec.Template.Annotations[renderedEngineAnnotation] = string(rendered)
	health := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromString("http")}}
	gpu := *resource.NewQuantity(int64(infd.Spec.GPUCount), resource.DecimalSI)
	dep.Spec.Template.Spec.Containers = []corev1.Container{{
		Name: "server",
		// spec.image, which the CEL rules pin to a measured or reviewed digest, so a mirror of that digest is what runs.
		Image: infd.Spec.Image,
		Args:  args,
		Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: servingPort(infd)}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{nvidiaGPUResource: gpu, corev1.ResourceMemory: engineMemoryRequest},
			Limits:   corev1.ResourceList{nvidiaGPUResource: gpu, corev1.ResourceMemory: engineMemoryLimit},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "dshm", MountPath: "/dev/shm"},
			{Name: "hf-cache", MountPath: "/root/.cache/huggingface"},
		},
		// Weights download and memory profiling take minutes, so startup is split from readiness as in config/vllm/deployment.yaml.
		StartupProbe:   &corev1.Probe{ProbeHandler: health, PeriodSeconds: 10, FailureThreshold: 90},
		ReadinessProbe: &corev1.Probe{ProbeHandler: health, PeriodSeconds: 5},
	}}
	shm := resource.MustParse("1Gi")
	dep.Spec.Template.Spec.Volumes = []corev1.Volume{
		// The engine's ring buffer needs more than a container's default 64 MiB /dev/shm.
		// It is memory-backed, so it is charged to the container's memory limit above.
		{Name: "dshm", EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &shm}},
		cache.volume(),
	}
	placeEngine(infd, dep, p.instanceTypes)
	return true
}

// placeEngine keeps an engine on whole cards of the instance types its profile was measured on, and says how long it stays on a node that stopped answering.
func placeEngine(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment, instanceTypes []string) {
	// Matches the taint infra/aws/cluster/eks.tf puts on the GPU node groups.
	dep.Spec.Template.Spec.Tolerations = append([]corev1.Toleration{{
		Key: "nvidia.com/gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule,
	}}, silentNodeTolerations(infd)...)
	dep.Spec.Template.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: instanceTypes},
				// The sharing node group is the same A10G advertised as several nvidia.com/gpu, so one of them is not the whole card the profile's 0.90 memory share assumes.
				// Only the exclusive GPU groups in infra/aws/cluster/eks.tf carry this label.
				{Key: exclusiveGPULabel, Operator: corev1.NodeSelectorOpIn, Values: []string{"true"}},
			},
		}}},
	}}
}

// silentNodeTolerations is how long the engine stays on a node Kubernetes marked for eviction.
// Without the field nothing is rendered, and the API server gives the Pod its own 300 s.
// Both taints get the wait, because a node whose kubelet answers that it is not Ready serves no better than a silent one.
func silentNodeTolerations(infd *platformv1.InferenceDeployment) []corev1.Toleration {
	if infd.Spec.Engine.SilentNodeSeconds == 0 {
		return nil
	}
	wait := func(key string) corev1.Toleration {
		return corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute,
			TolerationSeconds: new(int64(infd.Spec.Engine.SilentNodeSeconds))}
	}
	return []corev1.Toleration{wait(corev1.TaintNodeNotReady), wait(corev1.TaintNodeUnreachable)}
}

// engineLivenessFailures is how many unanswered calls in a row restart an engine; it is the readiness probe's own count.
const engineLivenessFailures = 3

// engineLiveness is the liveness probe of an engine with these startup and readiness probes.
//
// It asks what they ask, and it does not run until the startup probe has succeeded, so a model load is never cut short.
// It must be slower to give up than readiness, because leaving the Service costs a late engine nothing and a restart
// costs every request it holds.
// So each call may take a whole readiness period, where readiness allows one second, and the calls are a startup period apart.
// An engine that froze is given up after 25 to 35 s, where readiness takes 11 to 16 s.
//
// What says a busy engine answers in time is indirect.
// In the 48 archived hold-cap replays, with up to 64 streams at once, the most the engine runs, and prompts up to 7,695 tokens,
// no client waited longer than 0.55 s between two chunks, and the same process answers /health.
// Nobody timed /health itself, and a longer queue, a longer prompt, another model or a throttled CPU was not measured.
func engineLiveness(startup, readiness *corev1.Probe) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler:     startup.ProbeHandler,
		PeriodSeconds:    startup.PeriodSeconds,
		TimeoutSeconds:   readiness.PeriodSeconds,
		FailureThreshold: engineLivenessFailures,
	}
}

// engineCache is where an engine keeps the weights it downloads.
// By default it is an emptyDir, so every replaced Pod downloads the model again.
// On 2026-12-07 the engines' first downloads took about ten times as long as the day before, inside a cell whose fresh-engine budget is 600s.
// A hostPath lets a replaced Pod on the same node read what an earlier one downloaded.
// It is chosen only by resolveEngineCache, which hands one out only where an administrator asked for it and Pod Security allows it.
type engineCache struct {
	// hostPath is the node directory, or empty for the emptyDir.
	hostPath string
	// why says why the emptyDir was kept, for the annotation an operator reads.
	why string
}

// volume is the hf-cache volume this cache renders to.
func (c engineCache) volume() corev1.Volume {
	if c.hostPath == "" {
		return corev1.Volume{Name: "hf-cache", EmptyDir: &corev1.EmptyDirVolumeSource{}}
	}
	kind := corev1.HostPathDirectoryOrCreate
	return corev1.Volume{Name: "hf-cache", HostPath: &corev1.HostPathVolumeSource{Path: c.hostPath, Type: &kind}}
}

// describe is the annotation value, so the volume an engine got and the reason are readable without opening the Pod spec.
func (c engineCache) describe() string {
	if c.hostPath != "" {
		return "hostPath " + c.hostPath
	}
	if c.why == "" {
		return "emptyDir"
	}
	return "emptyDir: " + c.why
}

// engineCacheFor decides the cache for engines in ns, given the operator's --engine-weight-cache-dir.
// The directory is keyed by the namespace's UID as well as its name.
// Engines in one namespace share the directory, and engines in another namespace never see it.
// A namespace deleted and created again under the same name gets a new UID, so it never reads weights the earlier one left.
// Pod Security baseline and restricted refuse a hostPath volume, so only a namespace enforcing nothing or privileged gets one.
// Any other level, including one this code does not know, keeps the emptyDir rather than getting a Deployment that can create no Pod.
// That label is the only Pod Security the operator can see; a cluster-wide default set in the API server's admission configuration is not, which is why the opt-in label is required as well.
func engineCacheFor(dir string, ns *corev1.Namespace) engineCache {
	if dir == "" {
		return engineCache{why: "the operator runs without --engine-weight-cache-dir"}
	}
	if ns.Labels[weightCacheOptInLabel] != weightCacheOptInHostPath {
		return engineCache{why: fmt.Sprintf("namespace %s is not labelled %s=%s", ns.Name, weightCacheOptInLabel, weightCacheOptInHostPath)}
	}
	if level := ns.Labels[podSecurityEnforceLabel]; level != "" && level != "privileged" {
		return engineCache{why: fmt.Sprintf("namespace %s enforces Pod Security %q, which refuses hostPath volumes", ns.Name, level)}
	}
	return engineCache{hostPath: path.Join(dir, ns.Name+"-"+string(ns.UID))}
}

// ValidateEngineWeightCacheDir refuses a cache directory the operator should not hand to hostPath.
// A relative path has no meaning on the node.
// The root or a system directory such as /var/lib/kubelet would expose the node's own files to every engine.
// So only a directory below /var/lib/gpuaas, which nothing else on the node owns, is accepted.
func ValidateEngineWeightCacheDir(dir string) error {
	if dir == "" {
		return nil
	}
	if !path.IsAbs(dir) || path.Clean(dir) != dir {
		return fmt.Errorf("engine weight cache dir %q must be an absolute, clean path", dir)
	}
	if !strings.HasPrefix(dir, engineWeightCacheRoot+"/") {
		return fmt.Errorf("engine weight cache dir %q must be below %s, such as %s/hf-cache", dir, engineWeightCacheRoot, engineWeightCacheRoot)
	}
	return nil
}

const (
	// engineWeightCacheRoot is the node directory this platform owns for engine caches.
	engineWeightCacheRoot = "/var/lib/gpuaas"

	// weightCacheAnnotation records on the Deployment which cache volume its engines got and, for an emptyDir, why.
	weightCacheAnnotation = "platform.lkhun9311.github.io/engine-weight-cache"

	// weightCacheOptInLabel on a Namespace is an administrator's consent to node-local weight caching there.
	// Tenants cannot label their own namespace, so a tenant cannot turn on a volume that outlives its Pods and is not counted against its ephemeral-storage quota.
	weightCacheOptInLabel    = "platform.lkhun9311.github.io/engine-weight-cache"
	weightCacheOptInHostPath = "hostPath"

	podSecurityEnforceLabel = "pod-security.kubernetes.io/enforce"
)

// clearEngineResidue removes what mutateEngineDeployment set, when a Deployment it rendered goes back to the generic container.
// Only a template carrying the annotation is touched, so a legacy Deployment keeps whatever else manages it.
func clearEngineResidue(dep *appsv1.Deployment) {
	if _, rendered := dep.Spec.Template.Annotations[admissionAnnotation]; !rendered {
		return
	}
	clearTritonResidue(dep)
	delete(dep.Spec.Template.Annotations, admissionAnnotation)
	delete(dep.Spec.Template.Annotations, renderedEngineAnnotation)
	delete(dep.Annotations, renderedGenerationAnnotation)
	delete(dep.Annotations, weightCacheAnnotation)
	// The zero strategy is defaulted back to RollingUpdate, which a generic multi-replica service relies on.
	dep.Spec.Strategy = appsv1.DeploymentStrategy{}
	dep.Spec.Template.Spec.Volumes = nil
	dep.Spec.Template.Spec.Tolerations = nil
	dep.Spec.Template.Spec.Affinity = nil
}
