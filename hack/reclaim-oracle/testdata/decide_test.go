// This file is laid over pkg/scheduler of a Kueue release by hack/reclaim-oracle/build.sh and never enters Kueue's tree.
// It reads clusters of internal/reclaimoracle, builds them with the wrappers Kueue's own scheduler tests use,
// and answers with what Scheduler.getAssignments decides about the waiting job.
package scheduler

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"

	"sigs.k8s.io/controller-runtime/pkg/client"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

type oracleJob struct {
	Name     string `json:"name"`
	Queue    int    `json:"queue"`
	Priority int32  `json:"priority"`
	PerPod   [2]int `json:"perPod"`
	Pods     int    `json:"pods"`
	Nodes    []int  `json:"nodes"`
	At       int    `json:"at"`
}

type oracleCluster struct {
	Topology    bool     `json:"topology"`
	FairSharing bool     `json:"fairSharing"`
	Nodes       [][2]int `json:"nodes"`
	Queues      []struct {
		Name        string `json:"name"`
		Nominal     [2]int `json:"nominal"`
		BorrowLimit [2]int `json:"borrowLimit"`
	} `json:"queues"`
	Running      []oracleJob `json:"running"`
	Owner        oracleJob   `json:"owner"`
	OneNode      bool        `json:"oneNode"`
	WithinQueue  string      `json:"withinClusterQueue"`
	Reclaim      string      `json:"reclaimWithinCohort"`
	BorrowWithin string      `json:"borrowWithinCohort"`
	Threshold    *int32      `json:"maxPriorityThreshold"`
}

type oracleDecision struct {
	Mode    string   `json:"mode"`
	Targets []string `json:"targets"`
	Error   string   `json:"error,omitempty"`
}

const (
	oracleFlavor    = "cards"
	oracleTopology  = "hosts"
	oracleNodeLabel = "oracle/cards"
)

var oracleResources = [2]corev1.ResourceName{"nvidia.com/gpu", corev1.ResourceCPU}

func TestReclaimOracleServe(t *testing.T) {
	if os.Getenv("RECLAIM_ORACLE_SERVE") == "" {
		t.Skip("only the oracle starts this")
	}
	in := bufio.NewReader(os.NewFile(3, "clusters"))
	out := json.NewEncoder(os.NewFile(4, "decisions"))
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var c oracleCluster
		d := oracleDecision{}
		if err := json.Unmarshal(line, &c); err != nil {
			d.Error = err.Error()
		} else if d, err = oracleDecide(t.Context(), &c); err != nil {
			d = oracleDecision{Error: err.Error()}
		}
		if err := out.Encode(d); err != nil {
			t.Fatal(err)
		}
	}
}

// oracleWorkload builds a job's Workload, asking for one node where oneNode is set.
func oracleWorkload(j oracleJob, start time.Time, oneNode bool) *utiltestingapi.WorkloadWrapper {
	ps := utiltestingapi.MakePodSet(kueue.DefaultPodSetName, j.Pods)
	for r, name := range oracleResources {
		if j.PerPod[r] > 0 {
			ps.Request(name, strconv.Itoa(j.PerPod[r]))
		}
	}
	if oneNode {
		ps.RequiredTopologyRequest(corev1.LabelHostname)
	}
	return utiltestingapi.MakeWorkload(j.Name, "default").UID(types.UID(j.Name)).Priority(j.Priority).
		Creation(start.Add(time.Duration(j.At) * time.Second)).PodSets(*ps.Obj())
}

func oracleDecide(ctx context.Context, c *oracleCluster) (oracleDecision, error) {
	log := logr.Discard()
	ctx = logr.NewContext(ctx, log)
	start := time.Now().Truncate(time.Second).Add(-time.Hour)

	flavor := utiltestingapi.MakeResourceFlavor(oracleFlavor)
	if c.Topology {
		flavor.NodeLabel(oracleNodeLabel, "yes").TopologyName(oracleTopology)
	}
	var objs []client.Object
	objs = append(objs, utiltesting.MakeNamespace("default"))
	var nodes []*corev1.Node
	for i, size := range c.Nodes {
		name := "n" + strconv.Itoa(i)
		n := &corev1.Node{}
		n.Name = name
		n.Labels = map[string]string{corev1.LabelHostname: name, oracleNodeLabel: "yes"}
		n.Status.Allocatable = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("110")}
		for r, res := range oracleResources {
			n.Status.Allocatable[res] = *resource.NewQuantity(int64(size[r]), resource.DecimalSI)
		}
		n.Status.Capacity = n.Status.Allocatable
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
		nodes = append(nodes, n)
		objs = append(objs, n)
	}

	var running []*kueue.Workload
	for _, j := range c.Running {
		at := start.Add(time.Duration(j.At) * time.Second)
		psa := utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(int32(j.Pods))
		for r, name := range oracleResources {
			if j.PerPod[r] > 0 {
				psa.Assignment(name, oracleFlavor, strconv.Itoa(j.PerPod[r]*j.Pods))
			}
		}
		if c.Topology {
			ta := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname})
			for n := range c.Nodes {
				if pods := len(slices.DeleteFunc(slices.Clone(j.Nodes), func(x int) bool { return x != n })); pods > 0 {
					ta.Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n" + strconv.Itoa(n)}, int32(pods)).Obj())
				}
			}
			psa.TopologyAssignment(ta.Obj())
		}
		cq := kueue.ClusterQueueReference(c.Queues[j.Queue].Name)
		wl := oracleWorkload(j, start, false).
			ReserveQuotaAt(utiltestingapi.MakeAdmission(cq).PodSets(psa.Obj()).Obj(), at).AdmittedAt(true, at).Obj()
		running = append(running, wl)
		objs = append(objs, wl)
	}

	cl := utiltesting.NewClientBuilder().WithObjects(objs...).WithStatusSubresource(&kueue.Workload{}).Build()
	cache := schdcache.New(cl)
	for _, n := range nodes {
		cache.TASCache().SyncNode(n)
	}
	cache.AddOrUpdateResourceFlavor(log, flavor.Obj())
	if c.Topology {
		cache.AddOrUpdateTopology(log, utiltestingapi.MakeDefaultOneLevelTopology(oracleTopology))
	}
	for i, q := range c.Queues {
		quotas := utiltestingapi.MakeFlavorQuotas(oracleFlavor)
		for r, name := range oracleResources {
			limit := ""
			if q.BorrowLimit[r] >= 0 {
				limit = strconv.Itoa(q.BorrowLimit[r])
			}
			quotas.Resource(name, strconv.Itoa(q.Nominal[r]), limit)
		}
		w := utiltestingapi.MakeClusterQueue(q.Name).Cohort("cohort").ResourceGroup(*quotas.Obj())
		if i == c.Owner.Queue {
			p := kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicy(c.WithinQueue),
				ReclaimWithinCohort: kueue.PreemptionPolicy(c.Reclaim),
			}
			if !c.FairSharing {
				p.BorrowWithinCohort = &kueue.BorrowWithinCohort{
					Policy: kueue.BorrowWithinCohortPolicy(c.BorrowWithin), MaxPriorityThreshold: c.Threshold,
				}
			}
			w.Preemption(p)
		}
		if err := cache.AddClusterQueue(ctx, w.Obj()); err != nil {
			return oracleDecision{}, err
		}
	}
	for _, wl := range running {
		if !oracleAddWorkload(ctx, log, cache, wl) {
			return oracleDecision{}, fmt.Errorf("the cache did not take %s", wl.Name)
		}
	}

	var opts []Option
	if c.FairSharing {
		opts = append(opts, WithFairSharing(&config.FairSharing{
			PreemptionStrategies: []config.PreemptionStrategy{config.LessThanOrEqualToFinalShare, config.LessThanInitialShare},
		}))
	}
	s := New(qcache.NewManagerForUnitTests(cl, cache), cache, cl, &utiltesting.EventRecorder{}, opts...)
	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		return oracleDecision{}, err
	}
	// An inactive ClusterQueue is left out of the snapshot, and its jobs would then look like room.
	if len(snapshot.ClusterQueues()) != len(c.Queues) {
		return oracleDecision{}, fmt.Errorf("%d of %d ClusterQueues are active", len(snapshot.ClusterQueues()), len(c.Queues))
	}
	owner := oracleInfo(log, oracleWorkload(c.Owner, start, c.Topology && c.OneNode).Obj())
	owner.ClusterQueue = kueue.ClusterQueueReference(c.Queues[c.Owner.Queue].Name)
	return oracleAsk(ctx, log, s, owner, snapshot)
}

func oracleAnswer(mode fmt.Stringer, names []string) oracleDecision {
	slices.Sort(names)
	return oracleDecision{Mode: mode.String(), Targets: names}
}
