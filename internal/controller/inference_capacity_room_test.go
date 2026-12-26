package controller

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

const (
	roomNS    = "room"
	roomQueue = "gpu-room"
	roomNIC   = corev1.ResourceName("example.com/nic")
	roomShort = "0/1 nodes are available: 1 Insufficient nvidia.com/gpu. preemption: 0/1 nodes are available: 1 No preemption victims found for incoming pod."
)

// roomCase is a cluster with two old engines on one node, each holding 2 of every resource, and a new engine that asks for 2.
// Everything is full at 4, so a limit of 4 has room once one engine is gone and a limit of 3 has not.
type roomCase struct {
	node      *corev1.Node
	old       []corev1.Pod
	fresh     *corev1.Pod
	quota     *corev1.ResourceQuota
	limits    *corev1.LimitRange
	lq        *kueuev1beta1.LocalQueue
	cq        *kueuev1beta1.ClusterQueue
	workloads []*kueuev1beta1.Workload
	message   string
	created   bool
}

var roomResources = []corev1.ResourceName{nvidiaGPUResource, corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage, roomNIC}

func roomList(n string) corev1.ResourceList {
	l := corev1.ResourceList{}
	for _, name := range roomResources {
		l[name] = resource.MustParse(n)
	}
	return l
}

func newRoomCase(created, queued bool) *roomCase {
	c := &roomCase{created: created, message: "the scheduler finds no place for the new engine: " + roomShort}
	pod := func(name, node string) corev1.Pod {
		return corev1.Pod{Name: name, Namespace: roomNS, UID: types.UID(name), Labels: map[string]string{kueueQueueLabel: roomQueue},
			Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "server",
				Resources: corev1.ResourceRequirements{Requests: roomList("2"), Limits: roomList("2")}}}}}
	}
	c.node = &corev1.Node{Name: "a"}
	c.node.Status.Allocatable = roomList("4")
	c.node.Status.Allocatable[corev1.ResourcePods] = resource.MustParse("110")
	c.old = []corev1.Pod{pod("old-1", "a"), pod("old-2", "a")}
	fresh := pod("new", "")
	c.fresh = &fresh
	c.quota = &corev1.ResourceQuota{Name: "q", Namespace: roomNS}
	c.quota.Status.Hard, c.quota.Status.Used = corev1.ResourceList{}, corev1.ResourceList{}
	for _, name := range roomResources {
		c.quota.Status.Hard["requests."+name], c.quota.Status.Used["requests."+name] = resource.MustParse("4"), resource.MustParse("4")
	}
	active := []metav1.Condition{{Type: "Active", Status: metav1.ConditionTrue}}
	c.lq = &kueuev1beta1.LocalQueue{Name: roomQueue, Namespace: roomNS, Spec: kueuev1beta1.LocalQueueSpec{ClusterQueue: "cq"}, Status: kueuev1beta1.LocalQueueStatus{Conditions: active}}
	c.cq = &kueuev1beta1.ClusterQueue{Name: "cq", Status: kueuev1beta1.ClusterQueueStatus{Conditions: active}}
	fq, fu := kueuev1beta1.FlavorQuotas{Name: "gpu"}, kueuev1beta1.FlavorUsage{Name: "gpu"}
	flavors := map[corev1.ResourceName]kueuev1beta1.ResourceFlavorReference{}
	for _, name := range roomResources {
		fq.Resources = append(fq.Resources, kueuev1beta1.ResourceQuota{Name: name, NominalQuota: resource.MustParse("4")})
		fu.Resources = append(fu.Resources, kueuev1beta1.ResourceUsage{Name: name, Total: resource.MustParse("4")})
		flavors[name] = "gpu"
	}
	c.cq.Spec.ResourceGroups = []kueuev1beta1.ResourceGroup{{CoveredResources: roomResources, Flavors: []kueuev1beta1.FlavorQuotas{fq}}}
	c.cq.Status.FlavorsReservation = []kueuev1beta1.FlavorUsage{fu}
	workload := func(p *corev1.Pod) *kueuev1beta1.Workload {
		return &kueuev1beta1.Workload{Name: "pod-" + p.Name, Namespace: roomNS,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(p, corev1.SchemeGroupVersion.WithKind("Pod"))}}
	}
	for i := range c.old {
		wl := workload(&c.old[i])
		wl.Status.Admission = &kueuev1beta1.Admission{ClusterQueue: "cq", PodSetAssignments: []kueuev1beta1.PodSetAssignment{{Name: "main", Flavors: flavors, ResourceUsage: roomList("2")}}}
		c.workloads = append(c.workloads, wl)
	}
	if created && queued {
		c.fresh.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "kueue.x-k8s.io/admission"}}
		c.message = "Kueue has not admitted the new engine to the namespace's queue"
		wl := workload(c.fresh)
		wl.Status.ResourceRequests = []kueuev1beta1.PodSetRequest{{Name: "main", Resources: roomList("2")}}
		// Kueue's own words, as hack/ has them recorded from a real queue.
		wl.Status.Conditions = []metav1.Condition{{Type: kueuev1beta1.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: "Pending",
			Message: "couldn't assign flavors to pod set main: insufficient unused quota for nvidia.com/gpu in flavor gpu, 1 more needed, insufficient unused quota for cpu in flavor gpu, 500m more needed"}}
		c.workloads = append(c.workloads, wl)
	}
	if !created {
		c.message = `a ResourceQuota refuses the new engine: pods "new" is forbidden: exceeded quota: q, requested: requests.nvidia.com/gpu=2, used: requests.nvidia.com/gpu=4, limited: requests.nvidia.com/gpu=4`
		if !queued {
			delete(c.fresh.Labels, kueueQueueLabel)
		}
	}
	return c
}

func (c *roomCase) why(t *testing.T) string {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, platformv1.AddToScheme, kueuev1beta1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	objs := []client.Object{c.node, c.quota, c.lq, c.cq}
	if c.limits != nil {
		objs = append(objs, c.limits)
	}
	for i := range c.old {
		objs = append(objs, &c.old[i])
	}
	for _, wl := range c.workloads {
		objs = append(objs, wl)
	}
	block := &capacityBlock{proven: true, message: c.message}
	if c.created {
		block.pod = c.fresh
	}
	r := &InferenceDeploymentReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).Build()}
	why, err := r.whyNoRoomWithoutOne(t.Context(), roomNS, block, &corev1.PodTemplateSpec{Labels: c.fresh.Labels, Spec: c.fresh.Spec}, c.old)
	if err != nil {
		t.Fatal(err)
	}
	return why
}

// Mutations that turn this red: skip any one of the three checks in whyNoRoomWithoutOne, or compare one resource only.
func TestAnOldEngineIsGivenUpOnlyForEnoughOfEveryResource(t *testing.T) {
	for _, name := range roomResources {
		for _, enough := range []bool{true, false} {
			limit := resource.MustParse("4")
			if !enough {
				limit = resource.MustParse("3")
			}
			for where, c := range map[string]struct {
				created, queued bool
				set             func(*roomCase)
				why             string
			}{
				"node": {true, false, func(c *roomCase) { c.node.Status.Allocatable[name] = limit }, "an old engine's node would still be short of " + string(name)},
				"Kueue": {true, true, func(c *roomCase) {
					rs := c.cq.Spec.ResourceGroups[0].Flavors[0].Resources
					for i := range rs {
						if rs[i].Name == name {
							rs[i].NominalQuota = limit
						}
					}
				}, "ClusterQueue cq would still be short of " + string(name)},
				"ResourceQuota":        {false, false, func(c *roomCase) { c.quota.Status.Hard["requests."+name] = limit }, "ResourceQuota q would still be short of requests." + string(name)},
				"lowered quota's spec": {false, false, func(c *roomCase) { c.quota.Spec.Hard = corev1.ResourceList{"requests." + name: limit} }, "ResourceQuota q would still be short of requests." + string(name)},
			} {
				t.Run(fmt.Sprintf("%s/%s/enough=%v", where, strings.ReplaceAll(string(name), "/", "_"), enough), func(t *testing.T) {
					rc := newRoomCase(c.created, c.queued)
					c.set(rc)
					want := c.why
					if enough {
						want = ""
					}
					if got := rc.why(t); got != want {
						t.Errorf("why = %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// Mutation that turns a row red: drop the refusal whose words it expects.
func TestAnOldEngineIsKeptWhereRoomCannotBeShown(t *testing.T) {
	gated := func(c *roomCase) *kueuev1beta1.Workload { return c.workloads[2] }
	for name, c := range map[string]struct {
		created, queued bool
		set             func(*roomCase)
		why             string
	}{
		"no old engine":                {true, false, func(c *roomCase) { c.old = nil }, "there is no old engine"},
		"an old engine unplaced":       {true, false, func(c *roomCase) { c.old[1].Spec.NodeName = "" }, "has no node"},
		"an old engine's node gone":    {true, false, func(c *roomCase) { c.old[1].Spec.NodeName = "b" }, "the node of an old engine is gone"},
		"a node that takes it no more": {true, false, func(c *roomCase) { c.node.Spec.Unschedulable = true }, "its node does not take the new engine"},
		"no room for one more Pod":     {true, false, func(c *roomCase) { c.node.Status.Allocatable[corev1.ResourcePods] = resource.MustParse("1") }, "short of pods"},
		"a resource the node lacks":    {true, false, func(c *roomCase) { delete(c.node.Status.Allocatable, roomNIC) }, "short of example.com/nic"},
		"another reason of the scheduler": {true, false, func(c *roomCase) {
			c.message = "0/2 nodes are available: 1 Insufficient memory, 1 node(s) didn't satisfy existing pods anti-affinity rules."
		}, "anti-affinity rules"},
		"a message that cannot be read": {true, false, func(c *roomCase) { c.message = "no luck" }, "no luck"},
		"a volume claim": {true, false, func(c *roomCase) {
			c.fresh.Spec.Volumes = []corev1.Volume{{Name: "data", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "d"}}}
		}, "the volume data"},
		"a host port":      {true, false, func(c *roomCase) { c.fresh.Spec.Containers[0].Ports = []corev1.ContainerPort{{HostPort: 80}} }, "a host port"},
		"a resource claim": {true, false, func(c *roomCase) { c.fresh.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "x"}} }, "a resource claim"},
		"a required Pod affinity": {true, false, func(c *roomCase) {
			c.fresh.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: "x"}}}}
		}, "a required Pod affinity"},
		"a topology spread": {true, false, func(c *roomCase) {
			c.fresh.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{WhenUnsatisfiable: corev1.DoNotSchedule}}
		}, "a topology spread"},
		"a quota not counted": {false, false, func(c *roomCase) { delete(c.quota.Status.Used, "requests.memory") }, "has not counted its requests.memory"},
		"a quota on an unstated amount": {false, false, func(c *roomCase) {
			delete(c.fresh.Spec.Containers[0].Resources.Requests, "cpu")
			delete(c.fresh.Spec.Containers[0].Resources.Limits, "cpu")
		}, "requests.cpu, which the new engine does not state"},
		"a LimitRange's default over the quota": {false, false, func(c *roomCase) {
			delete(c.fresh.Spec.Containers[0].Resources.Requests, corev1.ResourceEphemeralStorage)
			delete(c.fresh.Spec.Containers[0].Resources.Limits, corev1.ResourceEphemeralStorage)
			c.limits = &corev1.LimitRange{Name: "l", Namespace: roomNS, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{Type: corev1.LimitTypeContainer,
				DefaultRequest: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("3")}}}}}
		}, "short of ephemeral-storage"},
		"more in the refusal than in the template": {false, false, func(c *roomCase) { c.message = strings.Replace(c.message, "gpu=2, used", "gpu=3, used", 1) }, "short of nvidia.com/gpu"},
		"a refusal that states nothing":            {false, false, func(c *roomCase) { c.message = "exceeded quota" }, "does not say what the new engine asks for"},
		"a limit over the quota": {false, false, func(c *roomCase) {
			c.quota.Status.Hard["limits.memory"], c.quota.Status.Used["limits.memory"] = resource.MustParse("3"), resource.MustParse("4")
		}, "short of limits.memory"},
		"no queue":             {true, true, func(c *roomCase) { c.lq.Name = "other" }, "does not exist"},
		"a stopped queue":      {true, true, func(c *roomCase) { c.cq.Status.Conditions = nil }, "admits nothing"},
		"a stopped LocalQueue": {true, true, func(c *roomCase) { c.lq.Status.Conditions = nil }, "admits nothing"},
		"another gate": {true, true, func(c *roomCase) {
			c.fresh.Spec.SchedulingGates = append(c.fresh.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: "example.com/hold"})
		}, "not a queue's"},
		"an old engine of another queue": {true, true, func(c *roomCase) { c.workloads[1].Status.Admission.ClusterQueue = "x" }, "not charged to the new one's"},
		"an uncounted new engine":        {true, true, func(c *roomCase) { gated(c).Status.ResourceRequests = nil }, "does not say that unused quota"},
		"quota reserved, a check pending": {true, true, func(c *roomCase) {
			gated(c).Status.Conditions[0].Status = metav1.ConditionTrue
		}, "does not say that unused quota"},
		"a deactivated Workload": {true, true, func(c *roomCase) { gated(c).Spec.Active = new(false) }, "does not say that unused quota"},
		"a resource the queue lacks": {true, true, func(c *roomCase) {
			gated(c).Status.ResourceRequests[0].Resources["example.com/other"] = resource.MustParse("1")
		}, "has no quota for example.com/other"},
		"a full node behind the gate": {true, true, func(c *roomCase) { c.node.Status.Allocatable[corev1.ResourceMemory] = resource.MustParse("3") }, "node would still be short of memory"},
		"a queue behind the quota": {false, true, func(c *roomCase) {
			c.cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("3")
		}, "Kueue has not seen the new engine yet"},
		"a namespace the queue does not match": {true, true, func(c *roomCase) {
			gated(c).Status.Conditions[0].Message = "workload namespace doesn't match ClusterQueue selector"
		}, "does not say that unused quota"},
		"a second reason of Kueue's": {true, true, func(c *roomCase) {
			gated(c).Status.Conditions[0].Message += ", untolerated taint {a b NoSchedule} in flavor other"
		}, "does not say that unused quota"},
		"a scoped quota the old engine may not count in": {false, false, func(c *roomCase) {
			c.quota.Spec.ScopeSelector = &corev1.ScopeSelector{MatchExpressions: []corev1.ScopedResourceSelectorRequirement{{
				ScopeName: corev1.ResourceQuotaScopePriorityClass, Operator: corev1.ScopeSelectorOpIn, Values: []string{"new"}}}}
		}, "ResourceQuota q would still be short"},
		"a neighbour that refuses it": {true, false, func(c *roomCase) {
			c.old = append(c.old, *c.old[0].DeepCopy())
			n := &c.old[2]
			n.Name, n.UID = "neighbour", "neighbour"
			n.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
			n.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey: corev1.LabelHostname, LabelSelector: &metav1.LabelSelector{MatchLabels: c.fresh.Labels}}}}}
		}, "Pod room/neighbour on an old engine's node may refuse"},
	} {
		t.Run(name, func(t *testing.T) {
			rc := newRoomCase(c.created, c.queued)
			c.set(rc)
			if got := rc.why(t); !strings.Contains(got, c.why) || got == "" {
				t.Errorf("why = %q, want it to say %q", got, c.why)
			}
		})
	}
}

// Kueue leaves out what its configuration excludes, so a Pod's CPU and memory need no quota in a queue that never counted them.
// Mutation that turns this red: weigh the Pod's own requests against the ClusterQueue.
func TestAQueueIsHeldOnlyToWhatKueueCounts(t *testing.T) {
	c := newRoomCase(true, true)
	gpus := corev1.ResourceList{nvidiaGPUResource: resource.MustParse("2")}
	flavor := &c.cq.Spec.ResourceGroups[0].Flavors[0]
	flavor.Resources = flavor.Resources[:1]
	for _, wl := range c.workloads {
		if wl.Status.Admission != nil {
			wl.Status.Admission.PodSetAssignments[0].ResourceUsage = gpus
		} else {
			wl.Status.ResourceRequests[0].Resources = gpus
		}
	}
	if got := c.why(t); got != "" {
		t.Errorf("why = %q, want room", got)
	}
}

// The tenant bundle counts CPU that only its LimitRange states, and a full GPU quota there is the ordinary case.
// Mutation that turns this red: leave the LimitRange's defaults out.
func TestALimitRangeStatesWhatTheTemplateLeavesOut(t *testing.T) {
	c := newRoomCase(false, false)
	delete(c.fresh.Spec.Containers[0].Resources.Requests, corev1.ResourceCPU)
	delete(c.fresh.Spec.Containers[0].Resources.Limits, corev1.ResourceCPU)
	c.limits = &corev1.LimitRange{Name: "l", Namespace: roomNS, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{Type: corev1.LimitTypeContainer,
		DefaultRequest: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}}}}}
	if got := c.why(t); got != "" {
		t.Errorf("why = %q, want room", got)
	}
}
