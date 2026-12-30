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

package controller

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/klog/v2"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpuclass"
)

func classJob(class string, gpus int32) *platformv1.MLTrainingJob {
	return &platformv1.MLTrainingJob{
		Name: "j", Namespace: "ns",
		Spec: platformv1.MLTrainingJobSpec{Queue: "q", Image: "busybox:1.36", GPUClass: class, GPUCount: gpus},
	}
}

// The toleration is the only thing that ties a job to the flavor of its class.
// Without it Kueue gives the job no class flavor at all, and with another class's it charges the wrong one.
func TestBuildJobStatesTheClassAsAToleration(t *testing.T) {
	got := BuildJob(classJob("a10g", 2)).Spec.Template.Spec.Tolerations
	want := []corev1.Toleration{gpuclass.Toleration("a10g")}
	if !equality.Semantic.DeepEqual(want, got) {
		t.Fatalf("tolerations:\nwant %+v\ngot  %+v", want, got)
	}
}

// A node selector is left for Kueue to write from the flavor it assigned.
// One rendered here would be enforced under the plain flavor too, where no node carries a class label.
func TestBuildJobRendersNoNodeSelector(t *testing.T) {
	spec := BuildJob(classJob("a10g", 2)).Spec.Template.Spec
	if len(spec.NodeSelector) != 0 || spec.Affinity != nil {
		t.Fatalf("BuildJob placed the Pod itself: selector %v, affinity %v", spec.NodeSelector, spec.Affinity)
	}
}

func TestBuildJobStatesNoClassWithoutADeviceOrAName(t *testing.T) {
	for name, mltj := range map[string]*platformv1.MLTrainingJob{
		"no device": classJob("a10g", 0),
		"no class":  classJob("", 1),
	} {
		if tol := BuildJob(mltj).Spec.Template.Spec.Tolerations; len(tol) != 0 {
			t.Errorf("%s: tolerations %v, want none", name, tol)
		}
	}
}

// A policy written before class limits existed must render the queue it always rendered.
// The whole spec is pinned, so a new field on the plain path is a change someone has to make here on purpose.
func TestPlainLimitRendersTheQueueItAlwaysDid(t *testing.T) {
	policy := &platformv1.GPUQuotaPolicy{Spec: platformv1.GPUQuotaPolicySpec{
		Tenant: "team", TargetNamespace: "team-ns", GPUClass: "l40s", TrainingQuota: true,
		Limits: platformv1.GPUQuotaLimits{GPUCount: 4},
	}}
	var cq kueuev1beta1.ClusterQueue
	applyClusterQueueSpec(&cq, policy)
	want := kueuev1beta1.ClusterQueueSpec{
		Cohort: "gpu-platform",
		NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpIn, Values: []string{"team-ns"},
		}}},
		ResourceGroups: []kueuev1beta1.ResourceGroup{{
			CoveredResources: []corev1.ResourceName{"nvidia.com/gpu"},
			Flavors: []kueuev1beta1.FlavorQuotas{{
				Name:      "gpu",
				Resources: []kueuev1beta1.ResourceQuota{{Name: "nvidia.com/gpu", NominalQuota: resource.MustParse("4")}},
			}},
		}},
		Preemption: &kueuev1beta1.ClusterQueuePreemption{
			ReclaimWithinCohort: kueuev1beta1.PreemptionPolicyAny,
			WithinClusterQueue:  kueuev1beta1.PreemptionPolicyLowerPriority,
		},
	}
	if !equality.Semantic.DeepEqual(want, cq.Spec) {
		t.Fatalf("ClusterQueue spec of a plain limit:\nwant %+v\ngot  %+v", want, cq.Spec)
	}
}

func TestClassLimitsRenderOneFlavorForEachClassSorted(t *testing.T) {
	policy := &platformv1.GPUQuotaPolicy{Spec: platformv1.GPUQuotaPolicySpec{
		Tenant: "team", TargetNamespace: "team-ns", TrainingQuota: true,
		Limits: platformv1.GPUQuotaLimits{GPUCount: 5, Classes: []platformv1.GPUClassLimit{
			{Class: "l40s", GPUCount: 3}, {Class: "h100", GPUCount: 0}, {Class: "a10g", GPUCount: 2},
		}},
	}}
	var cq kueuev1beta1.ClusterQueue
	applyClusterQueueSpec(&cq, policy)
	// A class at zero may not borrow either, or it would not be stopped.
	zero := resource.MustParse("0")
	want := []kueuev1beta1.FlavorQuotas{
		{Name: "gpu-a10g", Resources: []kueuev1beta1.ResourceQuota{{Name: "nvidia.com/gpu", NominalQuota: resource.MustParse("2")}}},
		{Name: "gpu-h100", Resources: []kueuev1beta1.ResourceQuota{{Name: "nvidia.com/gpu", NominalQuota: zero, BorrowingLimit: &zero}}},
		{Name: "gpu-l40s", Resources: []kueuev1beta1.ResourceQuota{{Name: "nvidia.com/gpu", NominalQuota: resource.MustParse("3")}}},
	}
	if len(cq.Spec.ResourceGroups) != 1 {
		t.Fatalf("resource groups: %+v", cq.Spec.ResourceGroups)
	}
	if got := cq.Spec.ResourceGroups[0].Flavors; !equality.Semantic.DeepEqual(want, got) {
		t.Fatalf("flavors:\nwant %+v\ngot  %+v", want, got)
	}
	// The policy's own list keeps the order its author wrote.
	if policy.Spec.Limits.Classes[0].Class != "l40s" {
		t.Fatal("rendering sorted the policy's own list")
	}
}

// shippedFlavors reads the flavors of config/kueue/resourceflavor.yaml by name.
func shippedFlavors(t *testing.T) map[string]kueuev1beta1.ResourceFlavor {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "kueue", "resourceflavor.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]kueuev1beta1.ResourceFlavor{}
	for doc := range strings.SplitSeq(string(raw), "\n---") {
		var rf kueuev1beta1.ResourceFlavor
		if err := yaml.UnmarshalStrict([]byte(doc), &rf); err != nil {
			t.Fatalf("parse a shipped flavor: %v", err)
		}
		out[rf.Name] = rf
	}
	return out
}

// kueueWouldOfferFlavor applies the taint rule Kueue applies before it gives a flavor to a pod set.
//
// It calls the helper Kueue's flavor assigner calls, with the filter the assigner passes: NoSchedule and NoExecute
// taints of the flavor must be tolerated by the Pod's tolerations plus the flavor's own.
// Quota is not modelled here; this is only the question of which flavors a Pod may be charged to at all.
func kueueWouldOfferFlavor(rf *kueuev1beta1.ResourceFlavor, pod *corev1.PodSpec) bool {
	tolerations := append(slices.Clone(pod.Tolerations), rf.Spec.Tolerations...)
	_, untolerated := corev1helpers.FindMatchingUntoleratedTaint(klog.Background(), rf.Spec.NodeTaints, tolerations,
		func(t *corev1.Taint) bool {
			return t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute
		}, true)
	return !untolerated
}

// The Pod of a job is offered the shipped flavor of its own class, the plain flavor, and no other.
// This is the tie between a job and one class's quota, checked on the file a cluster gets and the Pod the operator renders.
// Taking the taint out of a shipped flavor, or the toleration out of BuildJob, fails here.
func TestKueueOffersAJobOnlyTheFlavorOfItsClass(t *testing.T) {
	flavors := shippedFlavors(t)
	if len(flavors) < 3 {
		t.Fatalf("want the plain flavor and at least two class flavors, have %d", len(flavors))
	}
	for _, class := range []string{"a10g", "l40s", "t4"} {
		pod := BuildJob(classJob(class, 1)).Spec.Template.Spec
		for name, rf := range flavors {
			want := name == gpuclass.PlainFlavor || name == gpuclass.FlavorName(class)
			if got := kueueWouldOfferFlavor(&rf, &pod); got != want {
				t.Errorf("job of class %s and flavor %s: offered=%v, want %v", class, name, got, want)
			}
		}
	}
	// A Pod that names no class is offered the plain flavor alone, so under class limits it spends no class's quota.
	none := BuildJob(classJob("", 1)).Spec.Template.Spec
	for name, rf := range flavors {
		if got, want := kueueWouldOfferFlavor(&rf, &none), name == gpuclass.PlainFlavor; got != want {
			t.Errorf("job of no class and flavor %s: offered=%v, want %v", name, got, want)
		}
	}
}

// Kueue copies the assigned flavor's node labels into the Pod, and that copy is the only thing that places it.
// So each class flavor must select exactly its class, and the plain flavor must select nothing.
func TestTheNodeSelectorKueueWritesIsTheClass(t *testing.T) {
	for name, rf := range shippedFlavors(t) {
		if name == gpuclass.PlainFlavor {
			if len(rf.Spec.NodeLabels) != 0 {
				t.Errorf("the plain flavor selects nodes %v; a plain limit must run on any node", rf.Spec.NodeLabels)
			}
			continue
		}
		class := strings.TrimPrefix(name, "gpu-")
		want := map[string]string{gpuclass.Key: class}
		if !equality.Semantic.DeepEqual(rf.Spec.NodeLabels, want) {
			t.Errorf("flavor %s would place its Pods by %v, want %v", name, rf.Spec.NodeLabels, want)
		}
	}
}
