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

// Package gpuclass is the one place that says what a GPU class is.
//
// A class is defined by a Kueue ResourceFlavor and by nothing else.
// The admission webhook, the quota policy controller and the Job renderer all read the definition here, so a class
// cannot be known to one of them and unknown to another.
package gpuclass

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"
)

const (
	// Key is the node label that names a node's class.
	//
	// The same key is the taint a class flavor declares and the toleration a job of that class carries.
	// One key keeps the three from being renamed apart.
	Key = "platform.lkhun9311.github.io/gpu-class"

	// PlainFlavor is the flavor a policy with one plain limit charges.
	//
	// Its spec is empty, so it matches any node and counts cards of every class together.
	PlainFlavor = "gpu"

	// flavorPrefix makes a class flavor's name from its class.
	//
	// A fixed name lets the policy controller find the flavor of a class with one Get.
	flavorPrefix = "gpu-"
)

// FlavorName is the name of the ResourceFlavor that defines class.
func FlavorName(class string) string {
	return flavorPrefix + class
}

// Toleration is what a Pod carries to say which class it asks for.
//
// Kueue gives a pod set only a flavor whose nodeTaints it tolerates, so this is what ties a job to the flavor of its
// class and keeps it off the others.
// A toleration rather than a node selector, because the scheduler ignores a toleration on a node without the taint.
// A job charged to the plain flavor therefore still runs on nodes that carry no class label.
func Toleration(class string) corev1.Toleration {
	return corev1.Toleration{
		Key:      Key,
		Operator: corev1.TolerationOpEqual,
		Value:    class,
		Effect:   corev1.TaintEffectNoSchedule,
	}
}

// Of returns the class a ResourceFlavor defines, or "" for a flavor that is not a class flavor.
//
// A flavor that looks like a class flavor in one respect and fails another is an error and not a quiet "".
// Without its node label Kueue would charge the class and let the Pod run on any card.
// Without its taint, or with a toleration of its own for it, Kueue would hand the flavor to a job of another class.
// Either way the quota would count something other than what ran.
func Of(rf *kueuev1beta1.ResourceFlavor) (string, error) {
	class, labelled := rf.Spec.NodeLabels[Key]
	tainted := slices.ContainsFunc(rf.Spec.NodeTaints, func(t corev1.Taint) bool { return t.Key == Key })
	named := strings.HasPrefix(rf.Name, flavorPrefix)
	if !labelled && !tainted && !named {
		return "", nil
	}
	if !labelled || class == "" {
		return "", fmt.Errorf("ResourceFlavor %s has no spec.nodeLabels[%s], so its Pods would not be kept on one class", rf.Name, Key)
	}
	if rf.Name != FlavorName(class) {
		return "", fmt.Errorf("ResourceFlavor %s defines class %s and must be named %s", rf.Name, class, FlavorName(class))
	}
	want := corev1.Taint{Key: Key, Value: class, Effect: corev1.TaintEffectNoSchedule}
	if !slices.ContainsFunc(rf.Spec.NodeTaints, func(t corev1.Taint) bool {
		return t.Key == want.Key && t.Value == want.Value && t.Effect == want.Effect
	}) {
		return "", fmt.Errorf("ResourceFlavor %s has no spec.nodeTaints entry %s=%s:%s, so a job of another class could be charged to it",
			rf.Name, want.Key, want.Value, want.Effect)
	}
	// Kueue adds the flavor's own tolerations to the Pod's before it looks at the taint, so one that covers the taint
	// takes the taint away for everybody.
	if slices.ContainsFunc(rf.Spec.Tolerations, func(t corev1.Toleration) bool {
		return t.ToleratesTaint(klog.Background(), &want, true)
	}) {
		return "", fmt.Errorf("ResourceFlavor %s tolerates its own taint in spec.tolerations, so a job of any class could be charged to it", rf.Name)
	}
	return class, nil
}

// Known lists the classes the cluster's well formed class flavors define, sorted.
//
// A malformed class flavor is left out, so its class is refused instead of being charged wrongly.
func Known(ctx context.Context, r client.Reader) ([]string, error) {
	var list kueuev1beta1.ResourceFlavorList
	if err := r.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list ResourceFlavors: %w", err)
	}
	classes := make([]string, 0, len(list.Items))
	for i := range list.Items {
		if class, err := Of(&list.Items[i]); err == nil && class != "" {
			classes = append(classes, class)
		}
	}
	slices.Sort(classes)
	return classes, nil
}
