package controller

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	resourcehelper "k8s.io/component-helpers/resource"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"
)

// The rule of this file: an old engine is given up only when what it frees is shown to be enough for every resource the new one asks for,
// on a node that takes the new one and under every quota the new one has still to pass.
// The amounts are read around the cache, because an engine given up on a stale one would not come back.
// Whatever cannot be shown is a reason to wait, and the reason goes into the CapacityBlocked condition.

// +kubebuilder:rbac:groups="",resources=limitranges,verbs=list

// roomRequest is what the new engine asks for.
type roomRequest struct {
	pod              *corev1.Pod
	requests, limits corev1.ResourceList
	// created is false while a ResourceQuota refuses the Pod, and queued is true until Kueue has let it go to the scheduler.
	created, queued bool
}

// whyNoRoomWithoutOne says why giving up one old engine is not shown to make room, or returns "" when it is.
// Every old engine has to pass, because the Deployment controller chooses which one goes.
func (r *InferenceDeploymentReconciler) whyNoRoomWithoutOne(ctx context.Context, ns string, block *capacityBlock, tmpl *corev1.PodTemplateSpec, old []corev1.Pod) (string, error) {
	if len(old) == 0 {
		return "there is no old engine to give up", nil
	}
	// The refused Pod is read rather than the template where there is one, because admission may have added to it.
	want := roomRequest{pod: block.pod, created: block.pod != nil}
	if !want.created {
		want.pod = &corev1.Pod{Labels: tmpl.Labels, Annotations: tmpl.Annotations, Spec: *tmpl.Spec.DeepCopy()}
		if why, err := r.addDefaults(ctx, ns, &want.pod.Spec); why != "" || err != nil {
			return why, err
		}
	}
	want.queued = len(want.pod.Spec.SchedulingGates) > 0 || (!want.created && want.pod.Labels[kueueQueueLabel] != "")
	want.requests, want.limits = podRequests(want.pod), podLimits(want.pod)
	if why := unweighedNeed(&want.pod.Spec); why != "" {
		return why, nil
	}
	switch {
	case !want.created:
		// The refusal states amounts as admission saw them, so whatever else admission added to them shows there.
		if !want.addRefused(block.message) {
			return "the quota's refusal does not say what the new engine asks for", nil
		}
	case !want.queued:
		if why := unweighedRefusal(block.message); why != "" {
			return "the scheduler also says " + why + ", which no freed resource is shown to change", nil
		}
	}
	for i := range old {
		for _, check := range []func(context.Context, string, roomRequest, *corev1.Pod) (string, error){r.nodeShort, r.resourceQuotaShort, r.queueShort} {
			if why, err := check(ctx, ns, want, &old[i]); why != "" || err != nil {
				return why, err
			}
		}
	}
	return "", nil
}

// addDefaults gives a template's containers what the namespace's LimitRanges would, because a quota counts that as well.
// Where two LimitRanges give a default, the API server takes either, so the larger one is taken here.
func (r *InferenceDeploymentReconciler) addDefaults(ctx context.Context, ns string, spec *corev1.PodSpec) (string, error) {
	var ranges corev1.LimitRangeList
	if err := r.apiReader().List(ctx, &ranges, client.InNamespace(ns)); apierrors.IsForbidden(err) {
		return "the operator may not read the namespace's LimitRanges, which add to what a new engine asks for", nil
	} else if err != nil {
		return "", fmt.Errorf("list the limitranges of %s: %w", ns, err)
	}
	requests, limits := corev1.ResourceList{}, corev1.ResourceList{}
	for i := range ranges.Items {
		for _, item := range ranges.Items[i].Spec.Limits {
			if item.Type != corev1.LimitTypeContainer {
				continue
			}
			for name, q := range item.DefaultRequest {
				raise(requests, name, q)
			}
			for name, q := range item.Default {
				raise(limits, name, q)
			}
		}
	}
	for _, containers := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range containers {
			res := &containers[i].Resources
			// A stated limit is the request too where none is stated, before any LimitRange is looked at.
			res.Requests = withDefaults(withDefaults(res.Requests, res.Limits), requests)
			res.Limits = withDefaults(res.Limits, limits)
		}
	}
	return "", nil
}

func withDefaults(stated, defaults corev1.ResourceList) corev1.ResourceList {
	out := defaults.DeepCopy()
	if out == nil {
		out = corev1.ResourceList{}
	}
	maps.Copy(out, stated)
	return out
}

// addRefused raises the request to what a ResourceQuota's refusal says was asked, and reports whether it said so.
func (w *roomRequest) addRefused(message string) bool {
	_, rest, found := strings.Cut(message, "requested: ")
	asked, _, ended := strings.Cut(rest, ", used: ")
	if !found || !ended {
		return false
	}
	for item := range strings.SplitSeq(asked, ",") {
		name, value, ok := strings.Cut(strings.TrimSpace(item), "=")
		q, err := resource.ParseQuantity(value)
		if !ok || err != nil {
			return false
		}
		if limit, isLimit := strings.CutPrefix(name, "limits."); isLimit {
			raise(w.limits, corev1.ResourceName(limit), q)
		} else {
			raise(w.requests, corev1.ResourceName(strings.TrimPrefix(name, "requests.")), q)
		}
	}
	return true
}

func raise(l corev1.ResourceList, name corev1.ResourceName, q resource.Quantity) {
	if have := l[name]; q.Cmp(have) > 0 {
		l[name] = q
	}
}

// unweighedNeed names something the Pod needs of a node that is not an amount, so that no freed amount can show it is met.
// The renderings here ask for none of it, but admission may add to a Pod.
func unweighedNeed(spec *corev1.PodSpec) string {
	const tail = ", which is not weighed here"
	if a := spec.Affinity; a != nil && (a.PodAffinity != nil && len(a.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0 ||
		a.PodAntiAffinity != nil && len(a.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0) {
		return "the new engine has a required Pod affinity" + tail
	}
	if len(spec.ResourceClaims) > 0 {
		return "the new engine has a resource claim" + tail
	}
	if slices.ContainsFunc(spec.TopologySpreadConstraints, func(c corev1.TopologySpreadConstraint) bool { return c.WhenUnsatisfiable == corev1.DoNotSchedule }) {
		return "the new engine has a topology spread constraint" + tail
	}
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		if slices.ContainsFunc(c.Ports, func(p corev1.ContainerPort) bool { return p.HostPort != 0 || spec.HostNetwork }) {
			return "the new engine has a host port" + tail
		}
	}
	for i := range spec.Volumes {
		v := &spec.Volumes[i]
		if v.EmptyDir == nil && v.HostPath == nil && v.ConfigMap == nil && v.Secret == nil && v.DownwardAPI == nil && v.Projected == nil {
			return "the new engine has the volume " + v.Name + tail
		}
	}
	return ""
}

// unweighedRefusal returns the first reason in the scheduler's message that is neither a lack of an amount nor a node nodeAdmits judges.
// A message it cannot read is returned whole, so a scheduler that words it differently makes the rollout wait and say so.
func unweighedRefusal(message string) string {
	_, rest, ok := strings.Cut(message, " nodes are available: ")
	if !ok {
		return fmt.Sprintf("%q", message)
	}
	// What follows the first sentence is about preemption.
	rest, _, _ = strings.Cut(rest, ". ")
	for item := range strings.SplitSeq(strings.TrimSuffix(rest, "."), ", ") {
		_, reason, counted := strings.Cut(item, " ")
		known := slices.ContainsFunc([]string{"Insufficient ", "Too many pods", "node(s) didn't match Pod's node affinity/selector",
			"node(s) had untolerated taint", "node(s) were unschedulable"}, func(p string) bool { return strings.HasPrefix(reason, p) })
		if !counted || !known {
			return fmt.Sprintf("%q", item)
		}
	}
	return ""
}

// nodeShort checks the node of one old engine: it takes the new one, and has all the new one asks for once the old one is gone.
func (r *InferenceDeploymentReconciler) nodeShort(ctx context.Context, _ string, want roomRequest, old *corev1.Pod) (string, error) {
	if old.Spec.NodeName == "" {
		return "an old engine has no node, so it would free nothing", nil
	}
	var node corev1.Node
	if err := r.apiReader().Get(ctx, types.NamespacedName{Name: old.Spec.NodeName}, &node); apierrors.IsNotFound(err) {
		return "the node of an old engine is gone", nil
	} else if err != nil {
		return "", fmt.Errorf("get node %s: %w", old.Spec.NodeName, err)
	}
	if !nodeAdmits(ctx, want.pod, &node) {
		return "what an old engine frees would be no use, because its node does not take the new engine", nil
	}
	var pods corev1.PodList
	if err := r.apiReader().List(ctx, &pods, client.MatchingFields{"spec.nodeName": node.Name}); err != nil {
		return "", fmt.Errorf("list the pods on node %s: %w", node.Name, err)
	}
	used := corev1.ResourceList{}
	for i := range pods.Items {
		p := &pods.Items[i]
		if podFinished(p) {
			continue
		}
		if p.UID != old.UID && repels(p, want.pod) {
			return fmt.Sprintf("Pod %s/%s on an old engine's node may refuse the new one beside it", p.Namespace, p.Name), nil
		}
		addAll(used, podRequests(p))
	}
	freed := podRequests(old)
	for _, name := range sortedNames(want.requests) {
		if short(node.Status.Allocatable[name], used[name], freed[name], want.requests[name]) {
			return fmt.Sprintf("an old engine's node would still be short of %s", name), nil
		}
	}
	return "", nil
}

// repels reports whether a required anti-affinity of p selects other, whatever its namespaces and its topology are.
func repels(p, other *corev1.Pod) bool {
	if p.Spec.Affinity == nil || p.Spec.Affinity.PodAntiAffinity == nil {
		return false
	}
	return slices.ContainsFunc(p.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, func(t corev1.PodAffinityTerm) bool {
		sel, err := metav1.LabelSelectorAsSelector(t.LabelSelector)
		return err != nil || sel.Matches(labels.Set(other.Labels))
	})
}

// resourceQuotaShort checks every ResourceQuota of the namespace for a Pod that has not been created; one that has is counted already.
// Whether a quota with scopes counts the old engine is not worked out, so nothing is given back to one, and it can only make the rollout wait.
func (r *InferenceDeploymentReconciler) resourceQuotaShort(ctx context.Context, ns string, want roomRequest, old *corev1.Pod) (string, error) {
	if want.created {
		return "", nil
	}
	var quotas corev1.ResourceQuotaList
	if err := r.apiReader().List(ctx, &quotas, client.InNamespace(ns)); err != nil {
		return "", fmt.Errorf("list the resourcequotas of %s: %w", ns, err)
	}
	for i := range quotas.Items {
		q := &quotas.Items[i]
		oldRequests, oldLimits := podRequests(old), podLimits(old)
		if len(q.Spec.Scopes) > 0 || q.Spec.ScopeSelector != nil {
			oldRequests, oldLimits = nil, nil
		}
		// The spec is what will be enforced and the status what is enforced now, so the lower of the two is the limit.
		hard := q.Status.Hard.DeepCopy()
		if hard == nil {
			hard = corev1.ResourceList{}
		}
		for name, v := range q.Spec.Hard {
			if now, ok := hard[name]; !ok || v.Cmp(now) < 0 {
				hard[name] = v
			}
		}
		for _, name := range sortedNames(hard) {
			bare, isLimit := strings.CutPrefix(string(name), "limits.")
			asked, held := want.requests, oldRequests
			if isLimit {
				asked, held = want.limits, oldLimits
			} else if name == "count/pods" {
				bare = string(corev1.ResourcePods)
			} else {
				bare = strings.TrimPrefix(bare, "requests.")
			}
			need, asks := asked[corev1.ResourceName(bare)]
			if !asks {
				// The API server refuses a Pod that leaves these out under such a quota, so what the new engine would be given is not known.
				if bare == string(corev1.ResourceCPU) || bare == string(corev1.ResourceMemory) {
					return fmt.Sprintf("ResourceQuota %s counts %s, which the new engine does not state", q.Name, name), nil
				}
				continue
			}
			used, counted := q.Status.Used[name]
			if !counted {
				return fmt.Sprintf("ResourceQuota %s has not counted its %s yet", q.Name, name), nil
			}
			if short(hard[name], used, held[corev1.ResourceName(bare)], need) {
				return fmt.Sprintf("ResourceQuota %s would still be short of %s", q.Name, name), nil
			}
		}
	}
	return "", nil
}

// queueShort checks the ClusterQueue for a Pod Kueue has not let go.
// The amounts are those of Kueue's own Workloads, because its configuration may leave a resource out or turn one into another.
func (r *InferenceDeploymentReconciler) queueShort(ctx context.Context, ns string, want roomRequest, old *corev1.Pod) (string, error) {
	if !want.queued {
		return "", nil
	}
	if !want.created {
		return "Kueue has not seen the new engine yet, so what it would say is not known", nil
	}
	queue := want.pod.Labels[kueueQueueLabel]
	if queue == "" || slices.ContainsFunc(want.pod.Spec.SchedulingGates, func(g corev1.PodSchedulingGate) bool { return !strings.HasPrefix(g.Name, kueueGatePrefix) }) {
		return "the new engine is held by a gate that is not a queue's", nil
	}
	var lq kueuev1beta1.LocalQueue
	var cq kueuev1beta1.ClusterQueue
	err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: queue}, &lq)
	if err == nil {
		err = r.apiReader().Get(ctx, types.NamespacedName{Name: string(lq.Spec.ClusterQueue)}, &cq)
	}
	if apierrors.IsNotFound(err) {
		return "the queue " + queue + " does not exist", nil
	} else if err != nil {
		return "", fmt.Errorf("read the queue %s/%s: %w", ns, queue, err)
	}
	if !meta.IsStatusConditionTrue(lq.Status.Conditions, kueuev1beta1.LocalQueueActive) || !meta.IsStatusConditionTrue(cq.Status.Conditions, kueuev1beta1.ClusterQueueActive) {
		return "the queue " + queue + " admits nothing", nil
	}
	var workloads kueuev1beta1.WorkloadList
	if err := r.apiReader().List(ctx, &workloads, client.InNamespace(ns)); err != nil {
		return "", fmt.Errorf("list the workloads of %s: %w", ns, err)
	}
	held, flavors := corev1.ResourceList{}, map[corev1.ResourceName]kueuev1beta1.ResourceFlavorReference{}
	charged := workloadOf(&workloads, old)
	if charged == nil || charged.Status.Admission == nil || charged.Status.Admission.ClusterQueue != lq.Spec.ClusterQueue {
		return "an old engine is not charged to the new one's ClusterQueue", nil
	}
	for _, a := range charged.Status.Admission.PodSetAssignments {
		addAll(held, a.ResourceUsage)
		maps.Copy(flavors, a.Flavors)
	}
	wl := workloadOf(&workloads, want.pod)
	if wl == nil || len(wl.Status.ResourceRequests) == 0 || !ptr.Deref(wl.Spec.Active, true) || !quotaAlone(wl) {
		return "Kueue does not say that unused quota is all the new engine waits for", nil
	}
	need := corev1.ResourceList{}
	for _, p := range wl.Status.ResourceRequests {
		addAll(need, p.Resources)
	}
	for _, name := range sortedNames(need) {
		flavor, used := flavors[name], resource.Quantity{}
		nominal, limited := nominalQuota(&cq, flavor, name)
		if flavor == "" || !limited {
			return fmt.Sprintf("ClusterQueue %s has no quota for %s that an old engine is charged to", cq.Name, name), nil
		}
		for _, f := range cq.Status.FlavorsReservation {
			for _, u := range f.Resources {
				if f.Name == flavor && u.Name == name {
					used = u.Total
				}
			}
		}
		// What a cohort might lend beyond the nominal quota is not counted on.
		if short(nominal, used, held[name], need[name]) {
			return fmt.Sprintf("ClusterQueue %s would still be short of %s", cq.Name, name), nil
		}
	}
	return "", nil
}

// onlyUnusedQuota is Kueue's message when every flavor it tried lacks an amount that others are using.
// Kueue gives a namespace it does not match, a taint or a request beyond the queue's whole capacity the same condition and reason, so only the message tells them apart.
var onlyUnusedQuota = regexp.MustCompile(`^couldn't assign flavors to pod set \S+: ` + unusedQuota + `(, ` + unusedQuota + `)*$`)

const unusedQuota = `insufficient unused quota for \S+ in flavor \S+, \S+ more needed`

// quotaAlone reports whether Kueue's last word on a Workload is a lack of unused quota and nothing besides.
func quotaAlone(wl *kueuev1beta1.Workload) bool {
	c := meta.FindStatusCondition(wl.Status.Conditions, kueuev1beta1.WorkloadQuotaReserved)
	return c != nil && c.Status == metav1.ConditionFalse && onlyUnusedQuota.MatchString(c.Message)
}

func nominalQuota(cq *kueuev1beta1.ClusterQueue, flavor kueuev1beta1.ResourceFlavorReference, name corev1.ResourceName) (resource.Quantity, bool) {
	for _, g := range cq.Spec.ResourceGroups {
		for _, f := range g.Flavors {
			for _, q := range f.Resources {
				if f.Name == flavor && q.Name == name {
					return q.NominalQuota, true
				}
			}
		}
	}
	return resource.Quantity{}, false
}

// workloadOf is the Workload Kueue made for one Pod, or nil.
func workloadOf(list *kueuev1beta1.WorkloadList, p *corev1.Pod) *kueuev1beta1.Workload {
	for i := range list.Items {
		if metav1.IsControlledBy(&list.Items[i], p) {
			return &list.Items[i]
		}
	}
	return nil
}

// short reports whether need does not fit under limit once freed is given back from used.
func short(limit, used, freed, need resource.Quantity) bool {
	if need.Sign() <= 0 {
		return false
	}
	after := used.DeepCopy()
	after.Sub(freed)
	after.Add(need)
	return after.Cmp(limit) > 0
}

// podRequests is what the scheduler and a ResourceQuota count of one Pod, the Pod itself included.
func podRequests(p *corev1.Pod) corev1.ResourceList {
	// The status is read as well, because a Pod resized in place holds the larger of what it had and what it asks.
	l := resourcehelper.PodRequests(p, resourcehelper.PodResourcesOptions{UseStatusResources: true})
	l[corev1.ResourcePods] = resource.MustParse("1")
	return l
}

func podLimits(p *corev1.Pod) corev1.ResourceList {
	return resourcehelper.PodLimits(p, resourcehelper.PodResourcesOptions{})
}

func addAll(to, from corev1.ResourceList) {
	for name, q := range from {
		sum := to[name].DeepCopy()
		sum.Add(q)
		to[name] = sum
	}
}

// sortedNames keeps the first shortage named the same from look to look, so the condition does not change by itself.
func sortedNames(l corev1.ResourceList) []corev1.ResourceName {
	return slices.Sorted(maps.Keys(l))
}
