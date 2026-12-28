package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

func renderedTemplate(t *testing.T, infd *platformv1.InferenceDeployment, onto *appsv1.Deployment) corev1.PodTemplateSpec {
	t.Helper()
	(&InferenceDeploymentReconciler{}).mutateDeployment(infd, onto, "", engineCache{})
	return *onto.Spec.Template.DeepCopy()
}

// Absent, the engine is rendered byte for byte as before the field existed; the goldens hold the same for the committed objects.
// Set, the two tolerations are the only change, and taking the field away again takes them away.
// Mutations that turn this red: render the tolerations always, leave one of the two out, or leave Triton out.
func TestTheSilentNodeWaitIsTwoTolerationsAndNothingElse(t *testing.T) {
	for name, make := range map[string]func() *platformv1.InferenceDeployment{
		"vllm": func() *platformv1.InferenceDeployment { return engineInfD("") }, "triton": tritonInfD,
		"holdcap": func() *platformv1.InferenceDeployment { return engineInfD(platformv1.AdmissionModeHoldCap) },
		"delegated": func() *platformv1.InferenceDeployment {
			infd := engineInfD("")
			infd.Spec.EndpointSelection = platformv1.EndpointSelectionDelegated
			return infd
		},
	} {
		t.Run(name, func(t *testing.T) {
			dep := &appsv1.Deployment{}
			gpu := corev1.Toleration{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule}
			infd := make()
			absent := renderedTemplate(t, infd, dep)
			if !equality.Semantic.DeepEqual(absent.Spec.Tolerations, []corev1.Toleration{gpu}) {
				t.Fatalf("without the field the engine tolerates %v", absent.Spec.Tolerations)
			}
			infd.Spec.Engine.SilentNodeSeconds = 60
			set := renderedTemplate(t, infd, dep)
			wait := new(int64(60))
			want := []corev1.Toleration{gpu,
				{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: wait},
				{Key: "node.kubernetes.io/unreachable", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: wait}}
			if !equality.Semantic.DeepEqual(set.Spec.Tolerations, want) {
				t.Fatalf("with the field the engine tolerates %v", set.Spec.Tolerations)
			}
			set.Spec.Tolerations = absent.Spec.Tolerations
			infd.Spec.Engine.SilentNodeSeconds = 0
			for what, other := range map[string]corev1.PodTemplateSpec{"setting": set, "removing": renderedTemplate(t, infd, dep)} {
				before, _ := json.Marshal(absent)
				after, _ := json.Marshal(other)
				if string(before) != string(after) {
					t.Errorf("%s the field changed more than the tolerations:\n%s\n%s", what, before, after)
				}
			}
		})
	}
}

// The wait is read off the Pod, so a toleration somebody else added is reported as it is.
// Mutations that turn a row red: take the longest wait instead of the shortest, or read a toleration without seconds as zero.
func TestTheWaitIsTheOneThePodCarries(t *testing.T) {
	taint := &corev1.Taint{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoExecute}
	on := func(key string, seconds *int64) corev1.Toleration {
		return corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: seconds}
	}
	for name, c := range map[string]struct {
		tolerations []corev1.Toleration
		wait        time.Duration
		ends        bool
	}{
		"none is no wait":                           {nil, 0, true},
		"another taint's":                           {[]corev1.Toleration{on(corev1.TaintNodeNotReady, new(int64(60)))}, 0, true},
		"the shortest of two":                       {[]corev1.Toleration{on("", new(int64(300))), on(taint.Key, new(int64(60)))}, time.Minute, true},
		"without seconds it does not end":           {[]corev1.Toleration{on(taint.Key, nil)}, 0, false},
		"below zero is no wait":                     {[]corev1.Toleration{on(taint.Key, new(int64(-5)))}, 0, true},
		"an end beside one that has none is an end": {[]corev1.Toleration{on("", nil), on(taint.Key, new(int64(60)))}, time.Minute, true},
	} {
		wait, ends := taintWait(context.Background(), &corev1.Pod{Spec: corev1.PodSpec{Tolerations: c.tolerations}}, taint)
		if wait != c.wait || ends != c.ends {
			t.Errorf("%s: %s, ends %v; want %s, %v", name, wait, ends, c.wait, c.ends)
		}
	}
}
