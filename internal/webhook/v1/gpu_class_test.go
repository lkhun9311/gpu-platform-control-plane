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

package v1

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpuclass"
)

// classFlavor is a ResourceFlavor that defines class the way config/kueue/resourceflavor.yaml does.
func classFlavor(class string) *kueuev1beta1.ResourceFlavor {
	rf := &kueuev1beta1.ResourceFlavor{}
	rf.Name = gpuclass.FlavorName(class)
	rf.Spec.NodeLabels = map[string]string{gpuclass.Key: class}
	rf.Spec.NodeTaints = []corev1.Taint{{Key: gpuclass.Key, Value: class, Effect: corev1.TaintEffectNoSchedule}}
	return rf
}

func classValidator(t *testing.T, objs ...runtime.Object) *MLTrainingJobValidator {
	t.Helper()
	if err := kueuev1beta1.AddToScheme(scheme.Scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	return validatorWith(t, objs...)
}

func withClass(class string) func(*platformv1.MLTrainingJob) {
	return func(m *platformv1.MLTrainingJob) { m.Spec.GPUClass = class }
}

func TestCreateRefusesAClassNoFlavorDefinesAndListsTheKnownOnes(t *testing.T) {
	plain := &kueuev1beta1.ResourceFlavor{}
	plain.Name = gpuclass.PlainFlavor
	v := classValidator(t, classFlavor("l40s"), classFlavor("a10g"), plain)

	_, err := v.ValidateCreate(context.Background(), job(withClass("h100")))
	if err == nil {
		t.Fatal("a job naming class h100 was admitted, and no flavor defines it")
	}
	for _, want := range []string{"spec.gpuClass", `"h100"`, `"a10g", "l40s"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %s: %v", want, err)
		}
	}
	if _, err := v.ValidateCreate(context.Background(), job(withClass("a10g"))); err != nil {
		t.Fatalf("a job naming a known class was refused: %v", err)
	}
}

// A flavor that lost its node labels would charge the class and place the Pod on any card.
// Its class is refused, which is how taking the labels out shows at the door.
func TestCreateRefusesTheClassOfAFlavorWithoutNodeLabels(t *testing.T) {
	broken := classFlavor("a10g")
	broken.Spec.NodeLabels = nil
	v := classValidator(t, broken, classFlavor("l40s"))
	if _, err := v.ValidateCreate(context.Background(), job(withClass("a10g"))); err == nil {
		t.Fatal("class a10g was admitted through a flavor that places its Pods nowhere in particular")
	}
}

// Fails closed: a list that cannot be read is not an empty list of classes and not a pass.
func TestTheClassCheckFailsClosed(t *testing.T) {
	v := &MLTrainingJobValidator{Reader: erroringClient{}}
	_, err := v.ValidateCreate(context.Background(), job(withClass("a10g")))
	if err == nil || !strings.Contains(err.Error(), "ResourceFlavors") {
		t.Fatalf("want an error about reading ResourceFlavors, got %v", err)
	}
}

// A job that asks for no device, or names no class, states no class to check.
// The class requirement itself is the static policy's rule and stays there.
func TestTheClassCheckReadsNothingWithoutADeviceOrAName(t *testing.T) {
	v := &MLTrainingJobValidator{Reader: erroringClient{}}
	for name, m := range map[string]*platformv1.MLTrainingJob{
		"no device": job(func(m *platformv1.MLTrainingJob) { m.Spec.GPUCount = 0; m.Spec.GPUClass = "h100" }),
		"no class":  job(nil),
	} {
		if _, err := v.ValidateCreate(context.Background(), m); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An update that leaves the class alone is not checked again.
// A flavor removed later would otherwise refuse the update that takes the finalizer off, and the job could never be deleted.
func TestUpdateChecksTheClassOnlyWhenItChanges(t *testing.T) {
	v := classValidator(t, classFlavor("l40s"))
	gone := job(withClass("a10g"))
	if _, err := v.ValidateUpdate(context.Background(), gone, gone.DeepCopy()); err != nil {
		t.Fatalf("an update that kept its class was refused: %v", err)
	}
	if _, err := v.ValidateUpdate(context.Background(), job(withClass("l40s")), job(withClass("h100"))); err == nil {
		t.Fatal("a change to an unknown class was admitted")
	}
	// Asking for a device for the first time states the class for the first time.
	noDevice := job(func(m *platformv1.MLTrainingJob) { m.Spec.GPUCount = 0; m.Spec.GPUClass = "h100" })
	if _, err := v.ValidateUpdate(context.Background(), noDevice, job(withClass("h100"))); err == nil {
		t.Fatal("a job that began asking for a device of an unknown class was admitted")
	}
}
