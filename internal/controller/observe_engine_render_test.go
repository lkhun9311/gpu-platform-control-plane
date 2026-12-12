package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// These manifests are the paid session's real engines, so rendering them catches drift between study inputs and controller output.
func TestObserveEngineRender(t *testing.T) {
	root := observeRepositoryRoot(t)
	cases := map[string]func(*testing.T) []byte{
		"observe study": func(t *testing.T) []byte {
			data, err := os.ReadFile(filepath.Join(root, "hack", "eks-serve", "observe-study", "engine.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			return data
		},
		"otel-a": func(t *testing.T) []byte {
			bash, err := exec.LookPath("bash")
			if err != nil {
				t.Skip("bash is absent")
			}
			outDir := t.TempDir()
			cmd := exec.Command(bash, filepath.Join(root, "hack", "otel-load-kind.sh"), "--render-vllm", outDir)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "ENGINE=vllm")
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("render vLLM tenant: %v\n%s", err, output)
			}
			data, err := os.ReadFile(filepath.Join(outDir, "manifests.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			return data
		},
	}

	for name, load := range cases {
		t.Run(name, func(t *testing.T) {
			infd := observeInferenceDeployment(t, load(t))
			dep := &appsv1.Deployment{}
			if !mutateEngineDeployment(infd, dep, engineCache{}) {
				t.Fatalf("profile %q has no engine rendering", infd.Spec.Engine.VLLM.Profile)
			}
			assertObservedEngine(t, infd, dep)
		})
	}
}

func observeRepositoryRoot(t *testing.T) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate test file")
	}
	root, err := filepath.Abs(filepath.Join(filepath.Dir(filename), "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func observeInferenceDeployment(t *testing.T, data []byte) *platformv1.InferenceDeployment {
	t.Helper()
	var found *platformv1.InferenceDeployment
	for _, document := range strings.Split(string(data), "\n---\n") {
		var typeMeta metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(document), &typeMeta); err != nil {
			t.Fatalf("decode YAML type: %v", err)
		}
		if typeMeta.Kind != "InferenceDeployment" {
			continue
		}
		if found != nil {
			t.Fatal("manifest contains more than one InferenceDeployment")
		}
		found = &platformv1.InferenceDeployment{}
		if err := yaml.Unmarshal([]byte(document), found); err != nil {
			t.Fatalf("decode InferenceDeployment: %v", err)
		}
	}
	if found == nil {
		t.Fatal("manifest contains no InferenceDeployment")
	}
	return found
}

func assertObservedEngine(t *testing.T, infd *platformv1.InferenceDeployment, dep *appsv1.Deployment) {
	t.Helper()
	if len(dep.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("rendered %d containers, want 1", len(dep.Spec.Template.Spec.Containers))
	}
	container := dep.Spec.Template.Spec.Containers[0]
	if container.Image != infd.Spec.Image {
		t.Errorf("container image %q, want CR image %q", container.Image, infd.Spec.Image)
	}
	if !regexp.MustCompile(`^.+@sha256:[0-9a-fA-F]{64}$`).MatchString(container.Image) {
		t.Errorf("container image %q is not pinned by digest", container.Image)
	}
	one := resource.MustParse("1")
	for name, resources := range map[string]corev1.ResourceList{
		"request": container.Resources.Requests,
		"limit":   container.Resources.Limits,
	} {
		gpu, ok := resources[nvidiaGPUResource]
		if !ok || gpu.Cmp(one) != 0 {
			t.Errorf("GPU %s is %s, want 1", name, gpu.String())
		}
	}
	if !slices.Contains(container.Ports, corev1.ContainerPort{Name: "http", ContainerPort: 8000}) {
		t.Errorf("container ports %v do not include http:8000", container.Ports)
	}
	startup := container.StartupProbe
	readiness := container.ReadinessProbe
	if startup == nil {
		t.Fatal("startup probe is absent")
	}
	if readiness == nil {
		t.Fatal("readiness probe is absent")
	}
	if startup.PeriodSeconds != 10 || startup.FailureThreshold != 90 {
		t.Errorf("startup probe period and failure threshold are %d and %d, want 10 and 90", startup.PeriodSeconds, startup.FailureThreshold)
	}
	if readiness.PeriodSeconds != 5 {
		t.Errorf("readiness probe period is %d, want 5", readiness.PeriodSeconds)
	}
	if readiness.HTTPGet == nil || readiness.HTTPGet.Path != "/health" {
		t.Errorf("readiness probe HTTP GET is %v, want /health", readiness.HTTPGet)
	}
	if startup.HTTPGet == nil || readiness.HTTPGet == nil || startup.HTTPGet.Path != readiness.HTTPGet.Path {
		t.Errorf("startup probe HTTP GET is %v, want the readiness health path", startup.HTTPGet)
	}
	if !slices.Contains(container.Args, "--no-enable-prefix-caching") {
		t.Errorf("container args %v do not disable prefix caching", container.Args)
	}
	revision := "--revision=" + infd.Spec.Engine.VLLM.ModelRevision
	if !slices.Contains(container.Args, revision) {
		t.Errorf("container args %v do not include %q", container.Args, revision)
	}
}
