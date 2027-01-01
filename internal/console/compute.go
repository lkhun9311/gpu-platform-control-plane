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

package console

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

// Every answer below is made field by field.
// An object is never passed on, because its spec holds commands, images and environment values.

type gpuHolder struct {
	Tenant    *string `json:"tenant"`
	Namespace string  `json:"namespace"`
	Pod       string  `json:"pod"`
	GPUs      int64   `json:"gpus"`
}

type nodeCondition struct {
	Phase        string       `json:"phase"`
	SignalSource string       `json:"signalSource,omitempty"`
	SignalCode   string       `json:"signalCode,omitempty"`
	Since        *metav1.Time `json:"since"`
}

type gpuNode struct {
	Name string `json:"name"`
	// Ready is nil when the node says nothing of itself.
	Ready       *bool  `json:"ready"`
	Schedulable bool   `json:"schedulable"`
	GPUClass    string `json:"gpuClass,omitempty"`
	GPUProduct  string `json:"gpuProduct,omitempty"`
	MachineType string `json:"machineType,omitempty"`
	// The three counts are nil when they are not known: the first two when the node reports no GPUs, and the third when the Pods could not be read.
	GPUs            *int64         `json:"gpus"`
	GPUsAllocatable *int64         `json:"gpusAllocatable"`
	GPUsHeld        *int64         `json:"gpusHeld"`
	Health          *nodeCondition `json:"health"`
	Holders         []gpuHolder    `json:"holders"`
}

type nodeAnswer struct {
	Sources   map[string]opsSource `json:"sources"`
	Truncated bool                 `json:"truncated"`
	Nodes     []gpuNode            `json:"nodes"`
}

// gpuNodes joins the nodes that have GPUs, or that the platform watches for GPU faults, with who holds them.
func (s *Server) gpuNodes(ctx context.Context, _ *http.Request) (any, *fault) {
	c := s.clusterRead(ctx)
	var nodes []corev1.Node
	var healths []platformv1.NodeHealth
	var pods []corev1.Pod
	var policies []platformv1.GPUQuotaPolicy
	rows(c, nodeKind, &nodes)
	figures(c, nodeHealthKind, &healths)
	figures(c, placedPods, &pods)
	figures(c, policyKind, &policies)
	c.wait.Wait()

	watched := map[string]platformv1.NodeHealth{}
	for _, h := range healths {
		// Two records of one node should not exist; the one that keeps work away is the one to show.
		if seen, ok := watched[h.Spec.NodeName]; !ok || seen.Status.Phase != "Quarantine" {
			watched[h.Spec.NodeName] = h
		}
	}
	whose := tenantsOf(policies)
	holders := map[string][]gpuHolder{}
	for _, p := range pods {
		if n := gpusOf(p.Spec); n > 0 {
			holders[p.Spec.NodeName] = append(holders[p.Spec.NodeName], gpuHolder{whose.of(p.Namespace), p.Namespace, p.Name, n})
		}
	}
	out := make([]gpuNode, 0, len(nodes))
	for _, n := range nodes {
		health, isWatched := watched[n.Name]
		node := gpuNode{
			Name: n.Name, Schedulable: !n.Spec.Unschedulable, GPUClass: health.Spec.GPUClass,
			GPUProduct: n.Labels["nvidia.com/gpu.product"], MachineType: n.Labels[corev1.LabelInstanceTypeStable],
			GPUs: quantity(n.Status.Capacity, gpuResource), GPUsAllocatable: quantity(n.Status.Allocatable, gpuResource),
			Holders: []gpuHolder{},
		}
		if !isWatched && node.GPUs == nil && len(holders[n.Name]) == 0 {
			continue
		}
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status != corev1.ConditionUnknown {
				node.Ready = new(cond.Status == corev1.ConditionTrue)
			}
		}
		if isWatched {
			node.Health = &nodeCondition{Phase: health.Status.Phase, Since: health.Status.LastTransitionTime}
			if f := health.Status.FaultSignal; f != nil {
				node.Health.SignalSource, node.Health.SignalCode = f.Source, f.Code
			}
		}
		if c.known(placedPods) {
			node.GPUsHeld = new(int64)
			for _, h := range holders[n.Name] {
				*node.GPUsHeld += h.GPUs
				node.Holders = append(node.Holders, h)
			}
		}
		out = append(out, node)
	}
	out = listed(c, out, func(a, b gpuNode) int { return strings.Compare(a.Name, b.Name) })
	return nodeAnswer{c.sources, c.cut, out}, nil
}

type clusterQueue struct {
	Name   string  `json:"name"`
	Tenant *string `json:"tenant"`
	Cohort string  `json:"cohort,omitempty"`
	activeQueue
	// GPUQuota is the queue's own GPUs, and nil when it gives out none.
	GPUQuota *int64 `json:"gpuQuota"`
	// The rest is Kueue's own count, and nil until Kueue has written one.
	GPUsUsed     *int64 `json:"gpusUsed"`
	GPUsBorrowed *int64 `json:"gpusBorrowed"`
	Waiting      *int32 `json:"waiting"`
	Admitted     *int32 `json:"admitted"`
}

type localQueue struct {
	Namespace    string  `json:"namespace"`
	Name         string  `json:"name"`
	Tenant       *string `json:"tenant"`
	ClusterQueue string  `json:"clusterQueue"`
	activeQueue
	GPUsUsed *int64 `json:"gpusUsed"`
	Waiting  *int32 `json:"waiting"`
	Admitted *int32 `json:"admitted"`
}

type queueAnswer struct {
	Sources       map[string]opsSource `json:"sources"`
	Truncated     bool                 `json:"truncated"`
	ClusterQueues []clusterQueue       `json:"clusterQueues"`
	LocalQueues   []localQueue         `json:"localQueues"`
}

// queues shows what Kueue shares out and to whom.
func (s *Server) queues(ctx context.Context, _ *http.Request) (any, *fault) {
	c := s.clusterRead(ctx)
	var shared []kueuev1beta1.ClusterQueue
	var local []kueuev1beta1.LocalQueue
	var policies []platformv1.GPUQuotaPolicy
	rows(c, clusterQueueKind, &shared)
	rows(c, localQueueKind, &local)
	figures(c, policyKind, &policies)
	c.wait.Wait()

	policyTenant := map[types.UID]string{}
	for _, p := range policies {
		// A policy without a UID would be the owner of every object that has none.
		if p.UID != "" {
			policyTenant[p.UID] = p.Spec.Tenant
		}
	}
	whose := tenantsOf(policies)
	big := make([]clusterQueue, 0, len(shared))
	for _, q := range shared {
		out := clusterQueue{
			Name: q.Name, Tenant: blank(policyTenant[ownedBy(q.ObjectMeta)]), Cohort: string(q.Spec.Cohort),
			activeQueue: activeOf(q.Status.Conditions), GPUQuota: nominalGPUs(q.Spec.ResourceGroups),
			GPUsUsed: flavorGPUs(q.Status.FlavorsUsage, usedGPUs), GPUsBorrowed: flavorGPUs(q.Status.FlavorsUsage, borrowedGPUs),
		}
		// Kueue leaves its counts out of a status it has not written, and they would decode to zero.
		if out.Active != nil {
			out.Waiting, out.Admitted = &q.Status.PendingWorkloads, &q.Status.AdmittedWorkloads
		}
		big = append(big, out)
	}
	small := make([]localQueue, 0, len(local))
	for _, q := range local {
		out := localQueue{
			Namespace: q.Namespace, Name: q.Name, Tenant: whose.of(q.Namespace), ClusterQueue: string(q.Spec.ClusterQueue),
			activeQueue: activeOf(q.Status.Conditions), GPUsUsed: localGPUs(q.Status.FlavorUsage),
		}
		if out.Active != nil {
			out.Waiting, out.Admitted = &q.Status.PendingWorkloads, &q.Status.AdmittedWorkloads
		}
		small = append(small, out)
	}
	big = listed(c, big, func(a, b clusterQueue) int { return strings.Compare(a.Name, b.Name) })
	small = listed(c, small, func(a, b localQueue) int {
		return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	return queueAnswer{c.sources, c.cut, big, small}, nil
}

func nominalGPUs(groups []kueuev1beta1.ResourceGroup) *int64 {
	var sum *int64
	for _, g := range groups {
		for _, f := range g.Flavors {
			for _, r := range f.Resources {
				if r.Name == gpuResource {
					if sum == nil {
						sum = new(int64)
					}
					*sum += r.NominalQuota.Value()
				}
			}
		}
	}
	return sum
}

// localGPUs is flavorGPUs for a LocalQueue, whose usage Kueue gives a type of its own.
func localGPUs(usage []kueuev1beta1.LocalQueueFlavorUsage) *int64 {
	var sum *int64
	for _, f := range usage {
		for _, r := range f.Resources {
			if r.Name == gpuResource {
				if sum == nil {
					sum = new(int64)
				}
				*sum += r.Total.Value()
			}
		}
	}
	return sum
}

// Where a workload that does not run yet stands.
const (
	stageQueued      = "queued"
	stageChecks      = "admissionChecks"
	stageDeactivated = "deactivated"
)

type waitingWorkload struct {
	Namespace string  `json:"namespace"`
	Name      string  `json:"name"`
	Tenant    *string `json:"tenant"`
	Queue     string  `json:"queue"`
	// OwnerKind and OwnerName are what the workload was made for, such as a Job.
	OwnerKind string `json:"ownerKind,omitempty"`
	OwnerName string `json:"ownerName,omitempty"`
	GPUs      int64  `json:"gpus"`
	Priority  *int32 `json:"priority"`
	Stage     string `json:"stage"`
	// Reason and Message are Kueue's own, and empty while Kueue has not looked at it.
	Reason  string `json:"reason"`
	Message string `json:"message"`
	// EvictedFor is why it was stopped, for one that ran before and waits again.
	EvictedFor string       `json:"evictedFor,omitempty"`
	CreatedAt  metav1.Time  `json:"createdAt"`
	Since      *metav1.Time `json:"since"`
}

type waitingAnswer struct {
	Sources   map[string]opsSource `json:"sources"`
	Truncated bool                 `json:"truncated"`
	Workloads []waitingWorkload    `json:"workloads"`
}

// waitingWorkloads lists what Kueue has not let start, the one that waits longest first.
func (s *Server) waitingWorkloads(ctx context.Context, _ *http.Request) (any, *fault) {
	c := s.clusterRead(ctx)
	var all []kueuev1beta1.Workload
	var policies []platformv1.GPUQuotaPolicy
	rows(c, workloadKind, &all)
	figures(c, policyKind, &policies)
	c.wait.Wait()

	whose := tenantsOf(policies)
	out := []waitingWorkload{}
	for _, w := range all {
		on := func(t string) bool { return meta.IsStatusConditionTrue(w.Status.Conditions, t) }
		if on(kueuev1beta1.WorkloadFinished) || on(kueuev1beta1.WorkloadAdmitted) || w.DeletionTimestamp != nil {
			continue
		}
		row := waitingWorkload{
			Namespace: w.Namespace, Name: w.Name, Tenant: whose.of(w.Namespace), Queue: string(w.Spec.QueueName),
			Priority: w.Spec.Priority, Stage: stageQueued, CreatedAt: w.CreationTimestamp,
		}
		if ref := metav1.GetControllerOf(&w); ref != nil {
			row.OwnerKind, row.OwnerName = ref.Kind, ref.Name
		}
		for _, p := range w.Spec.PodSets {
			row.GPUs += int64(p.Count) * gpusOf(p.Template.Spec)
		}
		if held := meta.FindStatusCondition(w.Status.Conditions, kueuev1beta1.WorkloadQuotaReserved); held != nil {
			row.Reason, row.Message, row.Since = held.Reason, held.Message, &held.LastTransitionTime
			if held.Status == metav1.ConditionTrue {
				row.Stage = stageChecks
			}
		}
		if w.Spec.Active != nil && !*w.Spec.Active {
			row.Stage = stageDeactivated
		}
		if e := meta.FindStatusCondition(w.Status.Conditions, kueuev1beta1.WorkloadEvicted); e != nil && e.Status == metav1.ConditionTrue {
			row.EvictedFor = e.Reason
		}
		out = append(out, row)
	}
	out = listed(c, out, func(a, b waitingWorkload) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt.Time), strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name))
	})
	return waitingAnswer{c.sources, c.cut, out}, nil
}

type trainingAttempt struct {
	Number            int32        `json:"number"`
	State             string       `json:"state"`
	Trigger           string       `json:"trigger,omitempty"`
	WaitingFor        string       `json:"waitingFor,omitempty"`
	Nodes             []string     `json:"nodes"`
	CreatedAt         *metav1.Time `json:"createdAt"`
	AllRanksReadyAt   *metav1.Time `json:"allRanksReadyAt"`
	FailureObservedAt *metav1.Time `json:"failureObservedAt"`
	StopConfirmedAt   *metav1.Time `json:"stopConfirmedAt"`
}

type trainingJob struct {
	Namespace string  `json:"namespace"`
	Name      string  `json:"name"`
	Tenant    *string `json:"tenant"`
	Queue     string  `json:"queue"`
	// Phase is empty until the controller has looked at the job.
	Phase      string `json:"phase"`
	GPUClass   string `json:"gpuClass,omitempty"`
	Pods       int32  `json:"pods"`
	GPUsPerPod int32  `json:"gpusPerPod"`
	GPUs       int64  `json:"gpus"`
	// Distributed says that each Pod is one rank of a group; the next two mean nothing without it.
	Distributed bool              `json:"distributed"`
	ReadyRanks  *int32            `json:"readyRanks"`
	MaxRestarts int32             `json:"maxRestarts"`
	Attempts    []trainingAttempt `json:"attempts"`
	CreatedAt   metav1.Time       `json:"createdAt"`
	AdmittedAt  *metav1.Time      `json:"admittedAt"`
	RunningAt   *metav1.Time      `json:"runningAt"`
	// AdmitToRunningSeconds is a decimal text, and nil when nobody watched the job start.
	AdmitToRunningSeconds *string      `json:"admitToRunningSeconds"`
	PhaseSince            *metav1.Time `json:"phaseSince"`
}

type trainingAnswer struct {
	Sources   map[string]opsSource `json:"sources"`
	Truncated bool                 `json:"truncated"`
	Jobs      []trainingJob        `json:"jobs"`
}

func (s *Server) trainingJobs(ctx context.Context, _ *http.Request) (any, *fault) {
	c := s.clusterRead(ctx)
	var all []platformv1.MLTrainingJob
	var policies []platformv1.GPUQuotaPolicy
	rows(c, trainingKind, &all)
	figures(c, policyKind, &policies)
	c.wait.Wait()

	whose := tenantsOf(policies)
	out := make([]trainingJob, 0, len(all))
	for _, j := range all {
		row := trainingJob{
			Namespace: j.Namespace, Name: j.Name, Tenant: whose.of(j.Namespace), Queue: j.Spec.Queue, Phase: j.Status.Phase,
			GPUClass: j.Spec.GPUClass, Pods: max(j.Spec.Parallelism, 1), GPUsPerPod: j.Spec.GPUCount, Attempts: []trainingAttempt{},
			CreatedAt: j.CreationTimestamp, AdmittedAt: j.Status.AdmittedAt, RunningAt: j.Status.RunningObservedAt,
			AdmitToRunningSeconds: blank(j.Status.AdmitToRunningSeconds), PhaseSince: j.Status.LastTransitionTime,
		}
		if d := j.Spec.Distributed; d != nil {
			row.Distributed, row.Pods, row.MaxRestarts, row.ReadyRanks = true, d.WorldSize, d.MaxRestarts, j.Status.ReadyRanks
		}
		row.GPUs = int64(row.Pods) * int64(row.GPUsPerPod)
		for _, a := range j.Status.Attempts {
			nodes := a.Nodes
			if nodes == nil {
				nodes = []string{}
			}
			row.Attempts = append(row.Attempts, trainingAttempt{a.Number, a.State, a.Trigger, a.WaitingFor, nodes,
				a.CreatedAt, a.AllRanksReadyAt, a.FailureObservedAt, a.StopConfirmedAt})
		}
		out = append(out, row)
	}
	out = listed(c, out, func(a, b trainingJob) int {
		return newestFirst(a.CreatedAt, b.CreatedAt, a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	return trainingAnswer{c.sources, c.cut, out}, nil
}

// Where the use beside a quota was counted.
const (
	usedInQueue     = "clusterQueue"
	usedInNamespace = "resourceQuota"
)

type quotaRow struct {
	Name      string `json:"name"`
	Tenant    string `json:"tenant"`
	Namespace string `json:"namespace"`
	GPUClass  string `json:"gpuClass,omitempty"`
	GPULimit  int32  `json:"gpuLimit"`
	// GPUsUsed is nil when what counts it did not answer or has not counted yet.
	GPUsUsed *int64 `json:"gpusUsed"`
	UsedFrom string `json:"usedFrom"`
	// RequestsPerMinute and Burst are nil when the policy sets no rate.
	RequestsPerMinute *int32 `json:"requestsPerMinute"`
	Burst             *int32 `json:"burst"`
	Phase             string `json:"phase"`
	// Reason and Message are the controller's own when the quota is not in force.
	Reason     string       `json:"reason,omitempty"`
	Message    string       `json:"message,omitempty"`
	PhaseSince *metav1.Time `json:"phaseSince"`
}

type quotaAnswer struct {
	Sources   map[string]opsSource `json:"sources"`
	Truncated bool                 `json:"truncated"`
	Quotas    []quotaRow           `json:"quotas"`
}

// quotas joins each policy with the one ledger that counts its GPUs.
func (s *Server) quotas(ctx context.Context, _ *http.Request) (any, *fault) {
	c := s.clusterRead(ctx)
	var policies []platformv1.GPUQuotaPolicy
	var shared []kueuev1beta1.ClusterQueue
	var counted []corev1.ResourceQuota
	rows(c, policyKind, &policies)
	figures(c, clusterQueueKind, &shared)
	figures(c, namespaceQuota, &counted)
	c.wait.Wait()

	// An object of the expected name that somebody else made counts something else, so only the owner joins them.
	inQueue, inNamespace := map[types.UID]*int64{}, map[types.UID]*int64{}
	for _, q := range shared {
		if p := ownedBy(q.ObjectMeta); p != "" {
			inQueue[p] = flavorGPUs(q.Status.FlavorsUsage, usedGPUs)
		}
	}
	for _, q := range counted {
		if p := ownedBy(q.ObjectMeta); p != "" {
			inNamespace[p] = quantity(q.Status.Used, quotaGPUs)
		}
	}
	out := make([]quotaRow, 0, len(policies))
	for _, p := range policies {
		row := quotaRow{
			Name: p.Name, Tenant: p.Spec.Tenant, Namespace: p.Spec.TargetNamespace, GPUClass: p.Spec.GPUClass,
			GPULimit: p.Spec.Limits.GPUCount, Phase: p.Status.Phase, PhaseSince: p.Status.LastTransitionTime,
			UsedFrom: usedInNamespace, GPUsUsed: inNamespace[p.UID],
		}
		if p.Spec.TrainingQuota {
			row.UsedFrom, row.GPUsUsed = usedInQueue, inQueue[p.UID]
		}
		if r := p.Spec.RateLimit; r != nil {
			row.RequestsPerMinute, row.Burst = &r.RequestsPerMinute, &r.Burst
		}
		if synced := meta.FindStatusCondition(p.Status.Conditions, "Synced"); synced != nil && synced.Status != metav1.ConditionTrue {
			row.Reason, row.Message = synced.Reason, synced.Message
		}
		out = append(out, row)
	}
	out = listed(c, out, func(a, b quotaRow) int {
		return cmp.Or(strings.Compare(a.Tenant, b.Tenant), strings.Compare(a.Name, b.Name))
	})
	return quotaAnswer{c.sources, c.cut, out}, nil
}

type recoveryTest struct {
	Namespace       string `json:"namespace"`
	Name            string `json:"name"`
	Scenario        string `json:"scenario"`
	TargetKind      string `json:"targetKind"`
	TargetName      string `json:"targetName"`
	TargetNamespace string `json:"targetNamespace,omitempty"`
	Phase           string `json:"phase"`
	// Verdict is nil without an answer, and a refused test has none.
	Verdict               *string `json:"verdict"`
	Reason                string  `json:"reason,omitempty"`
	WindowSeconds         int32   `json:"windowSeconds"`
	RecoversWithinSeconds int32   `json:"recoversWithinSeconds"`
	// ObservedUnhealthy says that the target was seen broken at all.
	ObservedUnhealthy  bool         `json:"observedUnhealthy"`
	RecoveredAtSeconds *int32       `json:"recoveredAtSeconds"`
	RelapsedAtSeconds  *int32       `json:"relapsedAtSeconds"`
	CreatedAt          metav1.Time  `json:"createdAt"`
	StartedAt          *metav1.Time `json:"startedAt"`
	LastObservedAt     *metav1.Time `json:"lastObservedAt"`
}

type recoveryAnswer struct {
	Sources   map[string]opsSource `json:"sources"`
	Truncated bool                 `json:"truncated"`
	Tests     []recoveryTest       `json:"tests"`
}

func (s *Server) recoveryTests(ctx context.Context, _ *http.Request) (any, *fault) {
	c := s.clusterRead(ctx)
	var all []platformv1.WorkloadRun
	rows(c, recoveryKind, &all)
	c.wait.Wait()

	out := make([]recoveryTest, 0, len(all))
	for _, w := range all {
		out = append(out, recoveryTest{
			Namespace: w.Namespace, Name: w.Name, Scenario: string(w.Spec.Scenario), TargetKind: w.Spec.Target.Kind,
			TargetName: w.Spec.Target.Name, TargetNamespace: w.Spec.Target.Namespace, Phase: string(w.Status.Phase),
			Verdict: blank(string(w.Status.Verdict)), Reason: w.Status.Reason, WindowSeconds: w.Spec.ObservationWindowSeconds,
			RecoversWithinSeconds: w.Spec.RecoversWithinSeconds, ObservedUnhealthy: w.Status.ObservedUnhealthy,
			RecoveredAtSeconds: w.Status.RecoveredAtSeconds, RelapsedAtSeconds: w.Status.RelapsedAtSeconds,
			CreatedAt: w.CreationTimestamp, StartedAt: w.Status.StartedAt, LastObservedAt: w.Status.LastObservedAt,
		})
	}
	out = listed(c, out, func(a, b recoveryTest) int {
		return newestFirst(a.CreatedAt, b.CreatedAt, a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	return recoveryAnswer{c.sources, c.cut, out}, nil
}

type engineDetail struct {
	// Kind is vllm or triton, and empty when the spec names neither.
	Kind              string `json:"kind"`
	Profile           string `json:"profile,omitempty"`
	ModelRevision     string `json:"modelRevision,omitempty"`
	Rollout           string `json:"rollout,omitempty"`
	CapacityPolicy    string `json:"capacityPolicy,omitempty"`
	SilentNodeSeconds int32  `json:"silentNodeSeconds,omitempty"`
	// Transport is what the spec asks for, and LiveTransport what the engines serve now.
	Transport     string `json:"transport,omitempty"`
	LiveTransport string `json:"liveTransport,omitempty"`
	GPUClass      string `json:"gpuClass,omitempty"`
	GPUsPerPod    int32  `json:"gpusPerReplica"`
}

type releaseDetail struct {
	// Owner is who may write a release, and empty when no release tool has taken the deployment.
	Owner string `json:"owner,omitempty"`
	// ID and Generation are of the last release that the control API wrote, which Current says is still what the spec asks for.
	ID         string `json:"id,omitempty"`
	Generation int64  `json:"generation,omitempty"`
	Current    bool   `json:"current"`
	// PreviousID is what a rollback goes back to.
	PreviousID string `json:"previousId,omitempty"`
}

type autoscalingDetail struct {
	MinReplicas               int32            `json:"minReplicas"`
	MaxReplicas               int32            `json:"maxReplicas"`
	TargetWaitingPerReplica   int32            `json:"targetWaitingPerReplica,omitempty"`
	TargetKVCacheUsagePercent int32            `json:"targetKVCacheUsagePercent,omitempty"`
	LastReading               *autoscalingRead `json:"lastReading"`
}

type autoscalingRead struct {
	DesiredReplicas     int32        `json:"desiredReplicas"`
	EnginesRead         int32        `json:"enginesRead"`
	WaitingRequests     int32        `json:"waitingRequests"`
	KVCacheUsagePercent int32        `json:"kvCacheUsagePercent"`
	LastScaleTime       *metav1.Time `json:"lastScaleTime"`
	ScaleDownSince      *metav1.Time `json:"scaleDownSince"`
}

type routingDetail struct {
	Policy                string `json:"policy,omitempty"`
	EndpointSelection     string `json:"endpointSelection,omitempty"`
	LiveEndpointSelection string `json:"liveEndpointSelection,omitempty"`
}

type admissionDetail struct {
	Mode     string           `json:"mode"`
	MaxHold  *metav1.Duration `json:"maxHold"`
	LiveMode string           `json:"liveMode,omitempty"`
}

type deploymentDetail struct {
	Namespace          string `json:"namespace"`
	Name               string `json:"name"`
	Model              string `json:"model"`
	Backend            string `json:"backend,omitempty"`
	Generation         int64  `json:"generation"`
	ObservedGeneration int64  `json:"observedGeneration"`
	Deleting           bool   `json:"deleting"`
	Phase              string `json:"phase"`
	// DesiredReplicas is nil when an autoscaler or somebody else sets the count, because spec.replicas is then only where it started.
	DesiredReplicas *int32             `json:"desiredReplicas"`
	ReadyReplicas   int32              `json:"readyReplicas"`
	CreatedAt       metav1.Time        `json:"createdAt"`
	PhaseSince      *metav1.Time       `json:"phaseSince"`
	Engine          engineDetail       `json:"engine"`
	Release         releaseDetail      `json:"release"`
	Autoscaling     *autoscalingDetail `json:"autoscaling"`
	Routing         routingDetail      `json:"routing"`
	Admission       *admissionDetail   `json:"admission"`
	Conditions      []condition        `json:"conditions"`
}

type deploymentAnswer struct {
	Sources    map[string]opsSource `json:"sources"`
	Deployment *deploymentDetail    `json:"deployment"`
}

// deploymentDetail shows one deployment without its image and its model's address, which name registries and buckets.
func (s *Server) deploymentDetail(ctx context.Context, r *http.Request) (any, *fault) {
	const source = "deployment"
	namespace, name := r.PathValue("namespace"), r.PathValue("name")
	if !tenantName.MatchString(namespace) || !objectName.MatchString(name) {
		return nil, badRequest("the namespace or the name is not one an object can have")
	}
	var d platformv1.InferenceDeployment
	err := s.readWhole(ctx, incident.Endpoint{URL: s.cfg.KubernetesURL}, platformAPI+"/namespaces/"+namespace+"/inferencedeployments/"+name, url.Values{}, &d)
	var status incident.StatusError
	switch {
	case errors.As(err, &status) && status == http.StatusNotFound:
		return nil, &fault{status: http.StatusNotFound, code: "not_found", message: "there is no such deployment"}
	case err == nil && d.Name != name:
		err = errNotAnObject
	}
	if err != nil {
		return deploymentAnswer{Sources: map[string]opsSource{source: missing(source, err)}}, nil
	}
	return deploymentAnswer{map[string]opsSource{source: answered("")}, detailOf(&d)}, nil
}

var errNotAnObject = errors.New("its answer is not the object asked for")

func detailOf(d *platformv1.InferenceDeployment) *deploymentDetail {
	out := &deploymentDetail{
		Namespace: d.Namespace, Name: d.Name, Model: d.Spec.Model.Name, Backend: d.Spec.Backend,
		Generation: d.Generation, ObservedGeneration: d.Status.ObservedGeneration, Deleting: d.DeletionTimestamp != nil,
		Phase: d.Status.Phase, ReadyReplicas: d.Status.ReadyReplicas, CreatedAt: d.CreationTimestamp, PhaseSince: d.Status.LastTransitionTime,
		Engine: engineDetail{
			Transport: d.Spec.EngineTransport, LiveTransport: d.Status.EngineTransport,
			GPUClass: d.Spec.GPUClass, GPUsPerPod: d.Spec.GPUCount,
		},
		Release:    releaseOf(d),
		Routing:    routingDetail{EndpointSelection: d.Spec.EndpointSelection, LiveEndpointSelection: d.Status.EndpointSelection},
		Conditions: make([]condition, 0, len(d.Status.Conditions)),
	}
	if d.Spec.Autoscaling == nil && d.Spec.ReplicasOwner != "External" {
		out.DesiredReplicas = &d.Spec.Replicas
	}
	if e := d.Spec.Engine; e != nil {
		out.Engine.Rollout, out.Engine.CapacityPolicy, out.Engine.SilentNodeSeconds = e.Rollout, e.CapacityPolicy, e.SilentNodeSeconds
		switch {
		case e.VLLM != nil:
			out.Engine.Kind, out.Engine.Profile, out.Engine.ModelRevision = "vllm", e.VLLM.Profile, e.VLLM.ModelRevision
		case e.Triton != nil:
			out.Engine.Kind, out.Engine.Profile, out.Engine.ModelRevision = "triton", e.Triton.Profile, e.Triton.ModelRevision
		}
	}
	if d.Spec.Routing != nil {
		out.Routing.Policy = d.Spec.Routing.Policy
	}
	if a := d.Spec.Autoscaling; a != nil {
		out.Autoscaling = &autoscalingDetail{a.MinReplicas, a.MaxReplicas, a.TargetWaitingPerReplica, a.TargetKVCacheUsagePercent, nil}
		if r := d.Status.Autoscaling; r != nil {
			out.Autoscaling.LastReading = &autoscalingRead{r.DesiredReplicas, r.ReadEngines, r.WaitingRequests, r.KVCacheUsagePercent, r.LastScaleTime, r.ScaleDownSince}
		}
	}
	if a := d.Spec.Admission; a != nil {
		out.Admission = &admissionDetail{Mode: a.Mode, MaxHold: a.MaxHold}
		if d.Status.Admission != nil {
			out.Admission.LiveMode = d.Status.Admission.Mode
		}
	}
	for _, c := range d.Status.Conditions {
		out.Conditions = append(out.Conditions, condition{c.Type, string(c.Status), c.Reason, c.Message, c.ObservedGeneration, c.LastTransitionTime})
	}
	return out
}

// releaseOf reads the names out of the control API's records on the object, and leaves out the image and the address they hold.
func releaseOf(d *platformv1.InferenceDeployment) releaseDetail {
	const prefix = "platform.lkhun9311.github.io/"
	out := releaseDetail{Owner: d.Labels[prefix+"release-owner"]}
	var last struct {
		ID         string `json:"id"`
		UID        string `json:"uid"`
		Generation int64  `json:"generation"`
	}
	recordedJSON(d.Annotations[prefix+"release"], &last)
	// A manifest copied from another object brings that one's record along, and nothing of it happened here.
	if last.UID == "" || last.UID != string(d.UID) {
		return out
	}
	var before struct {
		ID string `json:"id"`
	}
	recordedJSON(d.Annotations[prefix+"previous-release"], &before)
	out.ID, out.Generation, out.PreviousID = last.ID, last.Generation, before.ID
	// A release that changed nothing in the spec is recorded under a generation the object never reached.
	out.Current = last.Generation >= d.Generation
	return out
}
