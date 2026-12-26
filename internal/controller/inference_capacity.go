package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpumeter"
)

// docs/superpowers/specs/2026-12-26-capacity-aware-rollout-design.md says why the prediction only reports and why only a refusal by the cluster removes an engine.

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

const (
	// Reasons of the CapacityBlocked condition.
	capacityReasonNoSpareGPU     = "NoSpareGPU"
	capacityReasonUnschedulable  = "Unschedulable"
	capacityReasonQuotaExceeded  = "QuotaExceeded"
	capacityReasonAwaitingQuota  = "AwaitingQuotaAdmission"
	capacityReasonNothingBlocked = "NothingBlocked"

	// infdReasonCapacityBlocked is the Available=False reason while the cluster has refused a new engine a place.
	infdReasonCapacityBlocked = "CapacityBlocked"
	// infdReasonDeadlineExceeded is the reason the Deployment controller gives a rollout that made no progress in time.
	infdReasonDeadlineExceeded = "ProgressDeadlineExceeded"

	// capacityPoll is how soon an engine that is not Ready is looked at again.
	// The operator may not watch Pods, and a Pod that finds no place changes nothing on the Deployment.
	capacityPoll = 10 * time.Second

	// quotaGateSettle is how long a Pod may wait at Kueue's gate before that reads as a lack of quota.
	// Kueue gates every Pod it manages, so a younger one is usually only on its way through.
	quotaGateSettle = 10 * time.Second

	// replaceOneAfter is how long the cluster must have refused a place before an old engine is given up for it.
	replaceOneAfter = 30 * time.Second

	kueueGatePrefix = "kueue.x-k8s.io/"
)

// capacityBlock is why a new engine has no room.
type capacityBlock struct {
	reason, message string
	// proven is true when the scheduler, Kueue or a quota refused the engine, and false for the controller's own prediction.
	proven bool
	// since is when the refusal began; zero for a prediction.
	since time.Time
}

// engineRollout is what the cluster shows of one Deployment's engines at one moment.
type engineRollout struct {
	at time.Time
	// fresh are the engines of the current template and old those of earlier ones; a terminating Pod is in neither.
	fresh, old []corev1.Pod
	// holding is true while an engine of an earlier template exists at all, terminating ones included.
	holding bool
	// block is a refusal by the cluster, never a prediction.
	block *capacityBlock
	// replaceable is true when giving up any one old engine would make room, and keep says why not.
	replaceable bool
	keep        string
	// replacing records that applyCapacityPolicy let the rollout stop an old engine.
	replacing bool
}

// observeRollout reads the engines of infd's Deployment before it is synced, or returns nil when infd renders no engine.
// The Pods are read around the cache, because the operator keeps no Pod informer.
// A Deployment that has converged is not looked into, so a steady engine costs no extra read.
func (r *InferenceDeploymentReconciler) observeRollout(ctx context.Context, infd *platformv1.InferenceDeployment) (*engineRollout, error) {
	if infd.Spec.Engine == nil {
		return nil, nil
	}
	ro := &engineRollout{at: r.now()}
	var dep appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKeyFromObject(infd), &dep); apierrors.IsNotFound(err) {
		return ro, nil
	} else if err != nil {
		return nil, fmt.Errorf("get deployment %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	// A Deployment of another owner is refused by the sync, so nothing here has to describe it.
	if !metav1.IsControlledBy(&dep, infd) {
		return ro, nil
	}
	if phase, _ := computeInfDPhase(infd, &dep); phase == infdPhaseReady {
		ro.holding = dep.Status.Replicas > 0
		return ro, nil
	}
	inUse := []client.ListOption{client.InNamespace(infd.Namespace), client.MatchingLabels{instanceLabel: infd.Name}}
	var sets appsv1.ReplicaSetList
	if err := r.apiReader().List(ctx, &sets, inUse...); err != nil {
		return nil, fmt.Errorf("list the replicasets of %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	// current maps each ReplicaSet of this Deployment to whether it renders the current template, and making is the one that does.
	current := map[types.UID]bool{}
	var making *appsv1.ReplicaSet
	for i := range sets.Items {
		if rs := &sets.Items[i]; metav1.IsControlledBy(rs, &dep) {
			current[rs.UID] = rendersTemplate(rs, &dep)
			if current[rs.UID] {
				making = rs
			}
		}
	}
	var pods corev1.PodList
	if err := r.apiReader().List(ctx, &pods, inUse...); err != nil {
		return nil, fmt.Errorf("list the engine pods of %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	for i := range pods.Items {
		p := pods.Items[i]
		owner := metav1.GetControllerOf(&p)
		if owner == nil || podFinished(&p) {
			continue
		}
		isFresh, ours := current[owner.UID]
		switch {
		case !ours:
		case !isFresh:
			ro.holding = true
			if p.DeletionTimestamp == nil {
				ro.old = append(ro.old, p)
			}
		case p.DeletionTimestamp == nil:
			ro.fresh = append(ro.fresh, p)
		}
	}
	ro.block = refusedPlace(making, ro.fresh, ro.at)
	if ro.block == nil || infd.Spec.Engine.CapacityPolicy != platformv1.CapacityPolicyReplaceOne {
		return ro, nil
	}
	var err error
	ro.keep, err = r.whyKeepOldEngines(ctx, infd.Namespace, &dep.Spec.Template, ro)
	ro.replaceable = err == nil && ro.keep == ""
	return ro, err
}

// refusedPlace reads from the new engines, or from their ReplicaSet when one could not be made, who refused them a place.
// The longest-standing refusal is returned.
// The Deployment's own ReplicaFailure is not read, because it may be copied from the ReplicaSet of an earlier template.
func refusedPlace(making *appsv1.ReplicaSet, fresh []corev1.Pod, now time.Time) *capacityBlock {
	var first *capacityBlock
	add := func(b *capacityBlock) {
		if first == nil || b.since.Before(first.since) {
			first = b
		}
	}
	for i := range fresh {
		p := &fresh[i]
		if p.Spec.NodeName != "" {
			continue
		}
		if slices.ContainsFunc(p.Spec.SchedulingGates, func(g corev1.PodSchedulingGate) bool { return strings.HasPrefix(g.Name, kueueGatePrefix) }) {
			if since := p.CreationTimestamp.Time; now.Sub(since) >= quotaGateSettle {
				add(&capacityBlock{reason: capacityReasonAwaitingQuota, proven: true, since: since,
					message: "Kueue has not admitted the new engine to the namespace's queue"})
			}
			continue
		}
		if c := podCondition(p, corev1.PodScheduled); c != nil && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
			reason := capacityReasonUnschedulable
			if strings.Contains(c.Message, "Insufficient "+string(nvidiaGPUResource)) {
				reason = capacityReasonNoSpareGPU
			}
			add(&capacityBlock{reason: reason, proven: true, since: c.LastTransitionTime.Time,
				message: "the scheduler finds no place for the new engine: " + c.Message})
		}
	}
	if making == nil {
		return first
	}
	for i := range making.Status.Conditions {
		c := &making.Status.Conditions[i]
		// Any other failure to create a Pod is not a lack of room, and is left to the Deployment's own deadline.
		if c.Type == appsv1.ReplicaSetReplicaFailure && c.Status == corev1.ConditionTrue && strings.Contains(c.Message, "exceeded quota") {
			add(&capacityBlock{reason: capacityReasonQuotaExceeded, proven: true, since: c.LastTransitionTime.Time,
				message: "a ResourceQuota refuses the new engine: " + c.Message})
		}
	}
	return first
}

// whyKeepOldEngines says why no old engine may be given up now, or returns "" when any one of them may.
// Every old engine has to pass, because the Deployment controller chooses which one goes.
func (r *InferenceDeploymentReconciler) whyKeepOldEngines(ctx context.Context, ns string, tmpl *corev1.PodTemplateSpec, ro *engineRollout) (string, error) {
	if ro.at.Sub(ro.block.since) < replaceOneAfter {
		return fmt.Sprintf("an old engine is given up only after %s without room", replaceOneAfter), nil
	}
	if _, starting := ro.starting(); starting {
		return "a new engine is still starting", nil
	}
	want := &corev1.Pod{Labels: tmpl.Labels, Spec: tmpl.Spec}
	need := gpumeter.EffectiveGPURequest(want, nvidiaGPUResource)
	placed := 0
	for i := range ro.old {
		p := &ro.old[i]
		if p.Spec.NodeName == "" {
			continue
		}
		placed++
		var node corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: p.Spec.NodeName}, &node); err != nil && !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("get node %s: %w", p.Spec.NodeName, err)
		} else if err != nil || !nodeAdmits(ctx, want, &node) || gpumeter.EffectiveGPURequest(p, nvidiaGPUResource) < need {
			return "the GPU of an old engine would be no use to the new one, because its node does not take the new engine", nil
		}
	}
	if placed == 0 {
		return "no old engine holds a GPU", nil
	}
	return r.quotaStaysFull(ctx, ns, ro.block.reason, want, ro.old)
}

// starting reports whether a new engine has a place and is not Ready, and since when the longest-waiting one has had it.
func (ro *engineRollout) starting() (time.Time, bool) {
	var since time.Time
	found := false
	for i := range ro.fresh {
		p := &ro.fresh[i]
		if p.Spec.NodeName == "" || podReady(p) {
			continue
		}
		at := p.CreationTimestamp.Time
		if c := podCondition(p, corev1.PodScheduled); c != nil && c.Status == corev1.ConditionTrue {
			at = c.LastTransitionTime.Time
		}
		if !found || at.Before(since) {
			since, found = at, true
		}
	}
	return since, found
}

// applyCapacityPolicy lets the rollout stop one old engine when the spec allows it and the cluster has refused the new one a place.
// before is the template as it was read; a rollout of another template starts from its own evidence.
// The surge stays, so the engine already waiting is the one that takes the freed GPU.
func (ro *engineRollout) applyCapacityPolicy(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment, before *corev1.PodTemplateSpec) {
	if ro == nil {
		return
	}
	if !equality.Semantic.DeepEqual(*before, dep.Spec.Template) {
		ro.holding = ro.holding || len(ro.fresh) > 0
		ro.fresh, ro.old, ro.block, ro.replaceable, ro.keep = nil, nil, nil, false, ""
		return
	}
	if !ro.replaceable || dep.Spec.Strategy.RollingUpdate == nil {
		return
	}
	target := replicaTarget(infd, dep)
	if target < 2 {
		ro.keep = "it is the last one serving, and only rollout Recreate accepts serving nothing"
		return
	}
	dep.Spec.Strategy.RollingUpdate.MaxUnavailable = new(oneUnavailableOf(target))
	ro.replacing = true
}

// oneUnavailableOf is a maxUnavailable that is one engine at target replicas and none at a single replica.
// The Deployment controller rounds a percentage down, so a hand that scales the Deployment to one between two reconciles cannot make the rollout stop the last engine.
// A scale-up in between would raise it above one, which is why the CRD refuses ReplaceOne where an outside autoscaler owns the count.
// Above 100 replicas no whole percentage is exactly one, and one drop from there to a single replica is not a case worth two engines at a time.
func oneUnavailableOf(target int32) intstr.IntOrString {
	if target > 100 {
		return intstr.FromInt32(1)
	}
	return intstr.FromString(fmt.Sprintf("%d%%", (100+target-1)/target))
}

// reportCapacity says whether a new engine lacks room, and keeps a lack of room from reading as a failed candidate.
//
// The Deployment controller gives up on any rollout after progressDeadlineSeconds, whatever held it, and that is the Degraded a release API ends on.
// So its verdict is set aside while the cluster refuses the engine a place, and for one more deadline after an engine got one late.
func (r *InferenceDeploymentReconciler) reportCapacity(ctx context.Context, infd *platformv1.InferenceDeployment, dep *appsv1.Deployment,
	ro *engineRollout, phase string, cond metav1.Condition, requeue time.Duration) (*capacityBlock, string, metav1.Condition, time.Duration, error) {
	if ro == nil || phase == infdPhaseReady || replicaTarget(infd, dep) == 0 {
		return nil, phase, cond, requeue, nil
	}
	lookAgain := func(in time.Duration) {
		if requeue == 0 || in < requeue {
			requeue = in
		}
	}
	lookAgain(capacityPoll)

	block := ro.block
	if block == nil && ro.undecided(dep) {
		var err error
		if block, err = r.predictBlock(ctx, &dep.Spec.Template); err != nil {
			return nil, phase, cond, requeue, err
		}
	}
	if block != nil && infd.Spec.Engine.CapacityPolicy == platformv1.CapacityPolicyReplaceOne {
		switch {
		case ro.replacing:
			block.message += "; replacing one old engine at a time"
		case ro.keep != "":
			block.message += "; no old engine is stopped for it: " + ro.keep
		}
	}

	waiting := infdPhaseProgressing
	if dep.Status.ReadyReplicas == 0 {
		waiting = infdPhasePending
	}
	since, starting := ro.starting()
	left := time.Duration(*dep.Spec.ProgressDeadlineSeconds)*time.Second - ro.at.Sub(since)
	switch {
	case block != nil && block.proven && !starting:
		if cond.Reason == infdReasonDeadlineExceeded {
			phase = waiting
		}
		cond.Reason, cond.Message = infdReasonCapacityBlocked, block.message
	case starting && left > 0 && cond.Reason == infdReasonDeadlineExceeded:
		phase = waiting
		cond.Reason, cond.Message = infdReasonRollout, "a new engine got its place late and is still starting"
		lookAgain(left)
	}
	return block, phase, cond, requeue, nil
}

// undecided reports whether a new engine is expected that nobody has yet given or refused a place.
func (ro *engineRollout) undecided(dep *appsv1.Deployment) bool {
	// Recreate frees the old engines' GPUs before it makes a new engine, so until they are gone a full node says nothing.
	if dep.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType && ro.holding {
		return false
	}
	return len(ro.fresh) == 0 || slices.ContainsFunc(ro.fresh, func(p corev1.Pod) bool { return p.Spec.NodeName == "" })
}

// predictBlock looks for a node that takes the template's Pod and has the GPUs it asks for, and returns nil when there is one.
// It is a prediction: another Pod may take the GPU first, and a preemption or a new node may make room it cannot see.
// The nodes come from the cache and the Pods from the API server, one list per GPU node until a spare is found.
func (r *InferenceDeploymentReconciler) predictBlock(ctx context.Context, tmpl *corev1.PodTemplateSpec) (*capacityBlock, error) {
	want := &corev1.Pod{Spec: tmpl.Spec}
	need := gpumeter.EffectiveGPURequest(want, nvidiaGPUResource)
	if need == 0 {
		return nil, nil
	}
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("list nodes for a spare GPU: %w", err)
	}
	admitting, total, held := 0, int64(0), int64(0)
	for i := range nodes.Items {
		node := &nodes.Items[i]
		gpus := node.Status.Allocatable[nvidiaGPUResource]
		if gpus.Value() == 0 || !nodeAdmits(ctx, want, node) {
			continue
		}
		var pods corev1.PodList
		if err := r.apiReader().List(ctx, &pods, client.MatchingFields{"spec.nodeName": node.Name}); err != nil {
			return nil, fmt.Errorf("list the pods on node %s: %w", node.Name, err)
		}
		var used int64
		for j := range pods.Items {
			if !podFinished(&pods.Items[j]) {
				used += gpumeter.EffectiveGPURequest(&pods.Items[j], nvidiaGPUResource)
			}
		}
		if gpus.Value()-used >= need {
			return nil, nil
		}
		admitting, total, held = admitting+1, total+gpus.Value(), held+used
	}
	if admitting == 0 {
		return &capacityBlock{reason: capacityReasonNoSpareGPU,
			message: "no spare GPU is expected for the new engine: no GPU node takes it, by its labels, taints or cordon"}, nil
	}
	return &capacityBlock{reason: capacityReasonNoSpareGPU, message: fmt.Sprintf(
		"no spare GPU is expected for the new engine: it needs %d on one node, and the %d GPU node(s) that take it have %d of %d requested",
		need, admitting, held, total)}, nil
}

// nodeAdmits reports whether pod's selector, affinity and tolerations let it onto node.
func nodeAdmits(ctx context.Context, pod *corev1.Pod, node *corev1.Node) bool {
	if node.Spec.Unschedulable {
		return false
	}
	if ok, err := nodeaffinity.GetRequiredNodeAffinity(pod).Match(node); err != nil || !ok {
		return false
	}
	_, untolerated := corev1helpers.FindMatchingUntoleratedTaint(logf.FromContext(ctx), node.Spec.Taints, pod.Spec.Tolerations,
		func(t *corev1.Taint) bool {
			return t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute
		}, false)
	return !untolerated
}

// podFinished reports a Pod whose containers have ended for good, which holds no GPU.
func podFinished(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

func podCondition(p *corev1.Pod, kind corev1.PodConditionType) *corev1.PodCondition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == kind {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

// setCapacityStatus writes the CapacityBlocked condition.
// One that was never blocked gets no condition, so an object that always had room reads as it did before the condition existed.
func setCapacityStatus(st *platformv1.InferenceDeploymentStatus, infd *platformv1.InferenceDeployment, block *capacityBlock) {
	if infd.Spec.Engine == nil {
		meta.RemoveStatusCondition(&st.Conditions, platformv1.ConditionCapacityBlocked)
		return
	}
	c := metav1.Condition{Type: platformv1.ConditionCapacityBlocked, Status: metav1.ConditionFalse, Reason: capacityReasonNothingBlocked,
		Message: "no new engine is waiting for room", ObservedGeneration: infd.Generation}
	if block != nil {
		c.Status, c.Reason, c.Message = metav1.ConditionTrue, block.reason, block.message
	} else if meta.FindStatusCondition(st.Conditions, platformv1.ConditionCapacityBlocked) == nil {
		return
	}
	meta.SetStatusCondition(&st.Conditions, c)
}
