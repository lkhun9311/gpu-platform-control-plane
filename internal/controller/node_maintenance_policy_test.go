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
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// What the control API may do to a node, asked as its service account of a real API server that holds the shipped role and policy.
//
// Mutations that turn this red: take any one validation out of the policy, or the version out of a patch below.
var _ = Describe("the node maintenance policy", Ordered, func() {
	const (
		own     = "platform.lkhun9311.github.io/maintenance"
		id      = "0b6c2c1e-5b0e-4b53-9d4e-6d1c0c3f7a11"
		another = "7f1d9f0a-2f5d-4a39-8a59-0f4b9a1d2c22"
	)
	ctx := context.Background()
	fault := corev1.Taint{Key: gpuFaultTaintKey, Value: "true", Effect: corev1.TaintEffectNoSchedule}
	mine := corev1.Taint{Key: own, Value: id, Effect: corev1.TaintEffectNoSchedule}
	var api client.Client
	var node *corev1.Node

	patch := func(body map[string]any) error {
		raw, err := json.Marshal(body)
		Expect(err).NotTo(HaveOccurred())
		return api.Patch(ctx, &corev1.Node{Name: node.Name}, client.RawPatch(types.MergePatchType, raw))
	}
	// The apiserver puts a not-ready taint on a new node by itself, so a patch starts from what the node has.
	taints := func(t ...corev1.Taint) map[string]any {
		return map[string]any{"spec": map[string]any{"taints": append(slices.Clone(node.Spec.Taints), t...)}}
	}

	BeforeAll(func() {
		root := filepath.Join("..", "..", "config", "node-maintenance")
		applyManifest(ctx, k8sClient, filepath.Join(root, "policy", "policy.yaml"))
		applyManifest(ctx, k8sClient, filepath.Join(root, "rights", "rbac.yaml"))
		as := rest.CopyConfig(cfg)
		as.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:control-api:control-api",
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:control-api", "system:authenticated"}}
		var err error
		api, err = client.New(as, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		// The policy is in force a moment after it is stored, and the role too.
		// Each try asks for another value, because one that was let through would make the next a change of nothing.
		probe := &corev1.Node{GenerateName: "probe-"}
		Expect(k8sClient.Create(ctx, probe)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, probe)).To(Succeed()) })
		node = probe
		try := 0
		Eventually(func() error {
			try++
			return patch(map[string]any{"metadata": map[string]any{"labels": map[string]any{"try": strconv.Itoa(try)}}})
		}, "30s", "100ms").Should(MatchError(ContainSubstring("nothing of a node but its taints")))
	})
	BeforeEach(func() {
		node = &corev1.Node{GenerateName: "maintained-", Labels: map[string]string{"gpu": "a10g"},
			Spec: corev1.NodeSpec{Taints: []corev1.Taint{fault}}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, node)).To(Succeed()) })
	})

	It("lets the taint of a maintenance go on and come off", func() {
		Expect(patch(taints(mine))).To(Succeed())
		Expect(patch(taints())).To(Succeed())
	})

	It("refuses every other change", func() {
		Expect(patch(map[string]any{"spec": map[string]any{"taints": []corev1.Taint{mine}}})).To(MatchError(ContainSubstring("no taint of a node but the one")))
		Expect(patch(taints(corev1.Taint{Key: "example.com/x", Effect: corev1.TaintEffectNoSchedule}))).
			To(MatchError(ContainSubstring("no taint of a node but the one")))
		evicts := mine
		evicts.Effect = corev1.TaintEffectNoExecute
		Expect(patch(taints(evicts))).To(MatchError(ContainSubstring("has the effect NoSchedule")))
		named := mine
		named.Value = "somebody"
		Expect(patch(taints(named))).To(MatchError(ContainSubstring("has the effect NoSchedule")))
		Expect(patch(taints(mine))).To(Succeed())
		other := mine
		other.Value = another
		Expect(patch(taints(other))).To(MatchError(ContainSubstring("that of another")))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
		for i := range node.Spec.Taints {
			if node.Spec.Taints[i].Key == own {
				node.Spec.Taints[i].Effect = corev1.TaintEffectPreferNoSchedule
			}
		}
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
		node.Spec.Taints = slices.DeleteFunc(node.Spec.Taints, func(t corev1.Taint) bool { return t.Key == own })
		Expect(patch(taints(other))).To(MatchError(ContainSubstring("that of another")))
		Expect(patch(taints(mine))).To(Succeed(), "a weakened taint is made whole again")
		Expect(patch(map[string]any{"spec": map[string]any{"unschedulable": true}})).
			To(MatchError(ContainSubstring("nothing of a node but its taints")))
		for _, metadata := range []map[string]any{{"labels": map[string]any{"gpu": "h100"}}, {"annotations": map[string]any{"a": "b"}},
			{"finalizers": []string{"example.com/f"}}} {
			Expect(patch(map[string]any{"metadata": metadata})).To(MatchError(ContainSubstring("nothing of a node but its taints")))
		}
	})

	It("refuses a patch of a node that changed or was replaced", func() {
		// The reconciler rests on both, and the Java tests can only assume them.
		stale := taints(mine)
		stale["metadata"] = map[string]any{"uid": node.UID, "resourceVersion": node.ResourceVersion}
		node.Labels["gpu"] = "a10"
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
		Expect(patch(stale)).To(MatchError(apierrors.IsConflict, "IsConflict"))
		// A node made again has another uid and another version, and the version is what answers.
		stale["metadata"] = map[string]any{"uid": another, "resourceVersion": node.ResourceVersion + "0"}
		Expect(patch(stale)).To(MatchError(apierrors.IsConflict, "IsConflict"))
		stale["metadata"] = map[string]any{"uid": another}
		Expect(patch(stale)).To(MatchError(apierrors.IsInvalid, "IsInvalid"))
	})

	It("has no right to delete a node or a Pod, and evicts only the Pod it names by uid", func() {
		Expect(apierrors.IsForbidden(api.Delete(ctx, node))).To(BeTrue())
		pod := &corev1.Pod{GenerateName: "p-", Namespace: "default",
			Spec: corev1.PodSpec{NodeName: node.Name, TerminationGracePeriodSeconds: new(int64(0)),
				Containers: []corev1.Container{{Name: "c", Image: "i"}}}}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		Expect(apierrors.IsForbidden(api.Delete(ctx, pod))).To(BeTrue())
		evict := func(uid types.UID) error {
			return api.SubResource("eviction").Create(ctx, pod, &policyv1.Eviction{
				DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}})
		}
		Expect(apierrors.IsConflict(evict(another))).To(BeTrue())
		Expect(evict(pod.UID)).To(Succeed())
	})
})
