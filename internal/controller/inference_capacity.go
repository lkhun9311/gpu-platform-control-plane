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
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpumeter"
)

// docs/superpowers/specs/2026-12-26-capacity-aware-rollout-design.md says why this only reports, and leaves every decision to stop an engine to the spec and the Deployment controller.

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

	kueueGatePrefix = "kueue.x-k8s.io/"
)

// capacityBlock is why a new engine has no room.
type capacityBlock struct {
	reason, message string
	// proven is true when the scheduler, Kueue or a quota refused the engine, and false for the controller's own count.
	proven bool
	// since is when the refusal began; zero for a count.
	since time.Time
	// pod is the engine Kueue holds at its gate, whose Workload has Kueue's own word on it; nil for any other refusal.
	pod *corev1.Pod
}

// engineRollout is what the cluster shows of one Deployment's engines at one moment.
type engineRollout struct {
	at time.Time
	// fresh are the engines of the current template, without a terminating one.
	fresh []corev1.Pod
	// holding is true while an engine of an earlier template exists at all, terminating ones included.
	holding bool
	// block is a refusal by the cluster, never a count.
	block *capacityBlock
	// createRefusal is why a new engine cannot be made, when that is not a quota, such as an admission webhook's words.
	createRefusal string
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
		case p.DeletionTimestamp == nil:
			ro.fresh = append(ro.fresh, p)
		}
	}
	ro.block = refusedPlace(making, ro.fresh, ro.at)
	if c := createFailure(making); c != nil && !isQuotaRefusal(c) {
		ro.createRefusal = clipMessage(c.Message)
	}
	if ro.block != nil && ro.block.reason == capacityReasonAwaitingQuota {
		if err := r.addKueueWord(ctx, ro.block); err != nil {
			return nil, err
		}
	}
	if ro.block != nil {
		ro.block.message = clipMessage(ro.block.message)
	}
	return ro, nil
}

// createFailure is why the ReplicaSet cannot make an engine, or nil when it can.
func createFailure(making *appsv1.ReplicaSet) *appsv1.ReplicaSetCondition {
	if making == nil {
		return nil
	}
	for i := range making.Status.Conditions {
		// A failure to delete has the same type and another reason.
		if c := &making.Status.Conditions[i]; c.Type == appsv1.ReplicaSetReplicaFailure && c.Status == corev1.ConditionTrue && c.Reason == "FailedCreate" {
			return c
		}
	}
	return nil
}

func isQuotaRefusal(c *appsv1.ReplicaSetCondition) bool {
	return strings.Contains(c.Message, "exceeded quota")
}

// clipMessage keeps a message from elsewhere well inside the length the API server allows a condition, because one too long would have every status update refused.
func clipMessage(s string) string {
	const most = 2048
	if r := []rune(s); len(r) > most {
		return string(r[:most]) + "..."
	}
	return s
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
				add(&capacityBlock{reason: capacityReasonAwaitingQuota, proven: true, since: since, pod: p,
					message: "Kueue has not admitted the new engine"})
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
	if c := createFailure(making); c != nil && isQuotaRefusal(c) {
		add(&capacityBlock{reason: capacityReasonQuotaExceeded, proven: true, since: c.LastTransitionTime.Time,
			message: "a ResourceQuota refuses the new engine: " + c.Message})
	}
	return first
}

// addKueueWord adds what Kueue wrote on the held engine's Workload, so the condition carries Kueue's reason and not a guess at it.
func (r *InferenceDeploymentReconciler) addKueueWord(ctx context.Context, block *capacityBlock) error {
	var workloads kueuev1beta1.WorkloadList
	if err := r.apiReader().List(ctx, &workloads, client.InNamespace(block.pod.Namespace)); err != nil {
		return fmt.Errorf("list the workloads of %s: %w", block.pod.Namespace, err)
	}
	for i := range workloads.Items {
		wl := &workloads.Items[i]
		if c := meta.FindStatusCondition(wl.Status.Conditions, kueuev1beta1.WorkloadQuotaReserved); c != nil && metav1.IsControlledBy(wl, block.pod) {
			block.message += ": " + c.Message
		}
	}
	return nil
}

// failureEvidence is the one place that says what makes a rollout past its progress deadline a failed one, or returns "" when nothing seen does.
// Only something that is there counts: an engine that has had its place and not been Ready for the whole deadline, a container that cannot start, or a refusal to make an engine that is not about room.
// An engine that is missing, waiting or Ready is no evidence, because the deadline also passes while an engine waits for room and stands for a moment after it got it.
func (ro *engineRollout) failureEvidence(deadline time.Duration) string {
	for i := range ro.fresh {
		p := &ro.fresh[i]
		if podReady(p) {
			continue
		}
		if why := cannotStart(p); why != "" {
			return "a new engine cannot start: " + why
		}
		// An engine that was Ready and has just stopped being so is not one that never started.
		ready := podCondition(p, corev1.PodReady)
		unreadyLong := ready == nil || ro.at.Sub(ready.LastTransitionTime.Time) >= deadline
		if c := podCondition(p, corev1.PodScheduled); c != nil && c.Status == corev1.ConditionTrue && ro.at.Sub(c.LastTransitionTime.Time) >= deadline && unreadyLong {
			return fmt.Sprintf("a new engine has had its place for %s and has not been Ready in that time", deadline)
		}
	}
	if ro.createRefusal != "" {
		return "a new engine cannot be made: " + ro.createRefusal
	}
	return ""
}

// cannotStart is why the kubelet cannot start one of the Pod's containers, or "".
func cannotStart(p *corev1.Pod) string {
	for _, st := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
		if w := st.State.Waiting; w != nil {
			switch w.Reason {
			case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull",
				"CreateContainerConfigError", "CreateContainerError", "RunContainerError", "CrashLoopBackOff":
				return clipMessage(strings.TrimSuffix(st.Name+": "+w.Reason+": "+w.Message, ": "))
			}
		}
	}
	return ""
}

// known says how far a rollout is that nothing has refused or failed.
func (ro *engineRollout) known(target int32) string {
	ready, placed := 0, 0
	for i := range ro.fresh {
		switch p := &ro.fresh[i]; {
		case podReady(p):
			ready++
		case p.Spec.NodeName != "":
			placed++
		}
	}
	return fmt.Sprintf("the rollout is past its progress deadline and nothing seen says that it failed: of %d engines %d new are Ready, %d are starting and %d have no place yet",
		target, ready, placed, len(ro.fresh)-ready-placed)
}

// startOver drops what was read of the last rollout when dep now renders another template than before.
func (ro *engineRollout) startOver(dep *appsv1.Deployment, before *corev1.PodTemplateSpec) {
	if ro == nil || equality.Semantic.DeepEqual(*before, dep.Spec.Template) {
		return
	}
	ro.holding = ro.holding || len(ro.fresh) > 0
	ro.fresh, ro.block, ro.createRefusal = nil, nil, ""
}

// reportCapacity says whether a new engine lacks room, and keeps a lack of room from reading as a failed candidate.
//
// The Deployment controller gives up on any rollout after progressDeadlineSeconds, whatever held it, and that is the Degraded a release API ends on.
// So its verdict is passed on only with evidence that an engine failed, and set aside otherwise.
func (r *InferenceDeploymentReconciler) reportCapacity(ctx context.Context, infd *platformv1.InferenceDeployment, dep *appsv1.Deployment,
	ro *engineRollout, phase string, cond metav1.Condition, requeue time.Duration) (*capacityBlock, string, metav1.Condition, time.Duration, error) {
	if ro == nil || phase == infdPhaseReady || replicaTarget(infd, dep) == 0 {
		return nil, phase, cond, requeue, nil
	}
	if requeue == 0 || capacityPoll < requeue {
		requeue = capacityPoll
	}

	block := ro.block
	if block == nil && ro.undecided(dep) {
		var err error
		if block, err = r.countSpareGPU(ctx, &dep.Spec.Template); err != nil {
			return nil, phase, cond, requeue, err
		}
	}
	waiting := infdPhaseProgressing
	if dep.Status.ReadyReplicas == 0 {
		waiting = infdPhasePending
	}
	if cond.Reason == infdReasonDeadlineExceeded {
		if why := ro.failureEvidence(time.Duration(*dep.Spec.ProgressDeadlineSeconds) * time.Second); why != "" {
			cond.Message += ": " + why
			return block, phase, cond, requeue, nil
		}
		phase = waiting
		cond.Reason, cond.Message = infdReasonRollout, ro.known(replicaTarget(infd, dep))
	}
	if block != nil && block.proven {
		cond.Reason, cond.Message = infdReasonCapacityBlocked, block.message
	}
	return block, phase, cond, requeue, nil
}

// undecided reports whether a new engine is expected that nobody has yet given or refused a place.
func (ro *engineRollout) undecided(dep *appsv1.Deployment) bool {
	// Without a surge an old engine's GPU is freed for the new one, so while one is there a full node says nothing.
	surges := dep.Spec.Strategy.RollingUpdate != nil && dep.Spec.Strategy.RollingUpdate.MaxSurge.IntValue() > 0
	if !surges && ro.holding {
		return false
	}
	return len(ro.fresh) == 0 || slices.ContainsFunc(ro.fresh, func(p corev1.Pod) bool { return p.Spec.NodeName == "" })
}

// countSpareGPU looks for a node that takes the template's Pod and has the GPUs it asks for, and returns nil when there is one.
// It is a count and decides nothing: another Pod may take the GPU first, and a preemption or a new node may make room it cannot see.
// The nodes come from the cache and the Pods from the API server, one list per GPU node until a spare is found.
func (r *InferenceDeploymentReconciler) countSpareGPU(ctx context.Context, tmpl *corev1.PodTemplateSpec) (*capacityBlock, error) {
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
			message: "the new engine may not fit: no node with a GPU takes it, by its labels, taints or cordon"}, nil
	}
	return &capacityBlock{reason: capacityReasonNoSpareGPU, message: fmt.Sprintf(
		"the new engine may not fit: it needs %d on one node, and the %d GPU node(s) that take it have %d of %d requested",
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
