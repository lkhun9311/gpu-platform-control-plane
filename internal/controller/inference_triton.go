package controller

import (
	"encoding/json"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

const (
	// tritonModelAnnotation and tritonConfigAnnotation hold the two files of Triton's model repository on the Pod template.
	// The kubelet writes them into the container through the downward API, so the engine's settings roll with the template.
	// A ConfigMap would need a new right for the operator and could change under a running rollout.
	tritonModelAnnotation  = "platform.lkhun9311.github.io/triton-model.json"
	tritonConfigAnnotation = "platform.lkhun9311.github.io/triton-config.pbtxt"

	tritonRepoVolume = "triton-repo"
	tritonRepoDir    = "/models"
	tritonFrontend   = "/opt/tritonserver/python/openai/openai_frontend/main.py"

	// tritonConfig selects Triton's vLLM backend with the one instance the sessions ran.
	tritonConfig = "backend: \"vllm\"\ninstance_group [{ count: 1, kind: KIND_MODEL }]\n"
)

// tritonModel is the backend's model.json, whose keys are vLLM engine arguments.
type tritonModel struct {
	Model                string  `json:"model"`
	Revision             string  `json:"revision"`
	DType                string  `json:"dtype"`
	MaxModelLen          int     `json:"max_model_len"`
	MaxNumSeqs           int     `json:"max_num_seqs"`
	GPUMemoryUtilization float64 `json:"gpu_memory_utilization"`
	EnablePrefixCaching  bool    `json:"enable_prefix_caching"`
	MaxNumBatchedTokens  int     `json:"max_num_batched_tokens"`
	AsyncScheduling      bool    `json:"async_scheduling"`
	GenerationConfig     string  `json:"generation_config"`
}

// tritonRequested reports whether the spec asks for a Triton engine.
func tritonRequested(infd *platformv1.InferenceDeployment) bool {
	return infd.Spec.Engine != nil && infd.Spec.Engine.Triton != nil
}

// tritonModelOf is the measured configuration of hack/eks-serve/gpu-case/triton.sh, for the model the spec names.
// It returns false for a profile nobody measured, which the CRD's enum refuses first.
func tritonModelOf(infd *platformv1.InferenceDeployment) (tritonModel, bool) {
	t := infd.Spec.Engine.Triton
	if t.Profile != platformv1.TritonProfile2610VLLMA10G {
		return tritonModel{}, false
	}
	return tritonModel{
		Model: strings.TrimPrefix(infd.Spec.Model.StorageURI, "hf://"), Revision: t.ModelRevision,
		// The sessions used 0.80 because vLLM found too little free memory for 0.90 inside the Triton container.
		DType: "half", MaxModelLen: 16384, MaxNumSeqs: 64, GPUMemoryUtilization: 0.80, MaxNumBatchedTokens: 512,
		GenerationConfig: "vllm",
	}, true
}

// mutateTritonDeployment renders the pinned Triton server onto the Deployment.
// It returns false for a profile with no rendering, as mutateEngineDeployment does.
func mutateTritonDeployment(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment, cache engineCache) bool {
	model, ok := tritonModelOf(infd)
	if !ok {
		return false
	}
	// A struct of strings and numbers cannot fail to marshal, so the error carries nothing.
	modelJSON, _ := json.Marshal(model)
	args := []string{
		tritonFrontend,
		"--model-repository", tritonRepoDir,
		"--tokenizer", model.Model,
		"--openai-port", strconv.Itoa(int(servingPort(infd))),
		"--default-max-tokens", strconv.Itoa(int(infd.Spec.Engine.Triton.DefaultMaxTokens)),
	}
	rendered, _ := json.Marshal(renderedEngine{Image: infd.Spec.Image, Args: args})

	if dep.Annotations == nil {
		dep.Annotations = map[string]string{}
	}
	dep.Annotations[renderedGenerationAnnotation] = strconv.FormatInt(infd.Generation, 10)
	dep.Annotations[weightCacheAnnotation] = cache.describe()
	dep.Spec.Strategy = engineStrategy(infd)
	tmpl := &dep.Spec.Template
	if tmpl.Annotations == nil {
		tmpl.Annotations = map[string]string{}
	}
	tmpl.Annotations[admissionAnnotation] = admissionLabel(infd)
	tmpl.Annotations[renderedEngineAnnotation] = string(rendered)
	tmpl.Annotations[tritonModelAnnotation] = string(modelJSON)
	tmpl.Annotations[tritonConfigAnnotation] = tritonConfig

	// Triton serves a model under the name of its directory, and the gateway sends spec.model.name.
	modelDir := tritonRepoDir + "/" + infd.Spec.Model.Name
	health := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health/ready", Port: intstr.FromString("http")}}
	gpu := *resource.NewQuantity(int64(infd.Spec.GPUCount), resource.DecimalSI)
	tmpl.Spec.Containers = []corev1.Container{{
		Name:  "server",
		Image: infd.Spec.Image,
		// The command replaces the image's entrypoint script, as it did in the sessions.
		Command: []string{"python3"},
		Args:    args,
		// The cache is named rather than left to HOME, which the image's user decides.
		Env:   []corev1.EnvVar{{Name: "HF_HOME", Value: "/root/.cache/huggingface"}},
		Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: servingPort(infd)}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{nvidiaGPUResource: gpu, corev1.ResourceMemory: engineMemoryRequest},
			Limits:   corev1.ResourceList{nvidiaGPUResource: gpu, corev1.ResourceMemory: engineMemoryLimit},
		},
		VolumeMounts: []corev1.VolumeMount{
			// Mounted file by file, because a volume's own hidden directories would read as models in the repository.
			{Name: tritonRepoVolume, MountPath: modelDir + "/1/model.json", SubPath: "model.json"},
			{Name: tritonRepoVolume, MountPath: modelDir + "/config.pbtxt", SubPath: "config.pbtxt"},
			{Name: "dshm", MountPath: "/dev/shm"},
			{Name: "hf-cache", MountPath: "/root/.cache/huggingface"},
		},
		StartupProbe:   &corev1.Probe{ProbeHandler: health, PeriodSeconds: 10, FailureThreshold: 90},
		ReadinessProbe: &corev1.Probe{ProbeHandler: health, PeriodSeconds: 5},
	}}
	file := func(path, annotation string) corev1.DownwardAPIVolumeFile {
		return corev1.DownwardAPIVolumeFile{Path: path, FieldRef: &corev1.ObjectFieldSelector{
			// The version is the API server's default, written out so that a rendering equals the stored copy.
			APIVersion: "v1", FieldPath: "metadata.annotations['" + annotation + "']"}}
	}
	shm := resource.MustParse("2Gi")
	tmpl.Spec.Volumes = []corev1.Volume{
		{Name: tritonRepoVolume, DownwardAPI: &corev1.DownwardAPIVolumeSource{DefaultMode: new(int32(0o644)), Items: []corev1.DownwardAPIVolumeFile{
			file("model.json", tritonModelAnnotation), file("config.pbtxt", tritonConfigAnnotation)}}},
		// The sessions' size; it is charged to the container's memory limit above.
		{Name: "dshm", EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &shm}},
		cache.volume(),
	}
	// Off as in the sessions: a Service named vllm would set VLLM_PORT to an address, and the backend's vLLM refuses to start on it.
	tmpl.Spec.EnableServiceLinks = new(false)
	placeEngine(infd, dep, a10gInstanceTypes)
	return true
}

// clearTritonResidue takes back what only the Triton rendering sets, when its Deployment goes to another server.
func clearTritonResidue(dep *appsv1.Deployment) {
	tmpl := &dep.Spec.Template
	if _, rendered := tmpl.Annotations[tritonModelAnnotation]; !rendered {
		return
	}
	delete(tmpl.Annotations, tritonModelAnnotation)
	delete(tmpl.Annotations, tritonConfigAnnotation)
	// The API server fills this in on a Pod and leaves a template's unset, as the other renderings do.
	tmpl.Spec.EnableServiceLinks = nil
}
