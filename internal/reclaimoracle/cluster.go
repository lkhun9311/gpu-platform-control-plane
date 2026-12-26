// Package reclaimoracle decides, by trying every set of victims, whether ending some running jobs would serve a waiting job,
// and compares that with what a Kueue release decides on the same cluster.
//
// It imports only the standard library and nothing of Kueue, so an error of Kueue cannot repeat itself in the answer it is held against.
// The rules, with the sentence of Kueue's documentation each comes from, are in results/2026-12-26-reclaim-oracle/README.md.
package reclaimoracle

import (
	"errors"
	"fmt"
	"math/bits"
	"slices"
)

// MaxRunning bounds the running jobs, because the search visits every subset of them.
const MaxRunning = 10

// Vec is an amount of each resource: cards, then CPUs.
type Vec [2]int

// ResourceNames names the entries of a Vec.
var ResourceNames = [2]string{"gpu", "cpu"}

func (v Vec) add(o Vec) Vec     { return Vec{v[0] + o[0], v[1] + o[1]} }
func (v Vec) sub(o Vec) Vec     { return Vec{v[0] - o[0], v[1] - o[1]} }
func (v Vec) times(n int) Vec   { return Vec{v[0] * n, v[1] * n} }
func (v Vec) within(o Vec) bool { return v[0] <= o[0] && v[1] <= o[1] }

// Policy is a ClusterQueue preemption policy, spelled as Kueue's API spells it.
type Policy string

// The policies of Kueue's API.
const (
	Never           Policy = "Never"
	Any             Policy = "Any"
	LowerPriority   Policy = "LowerPriority"
	LowerOrNewerEq  Policy = "LowerOrNewerEqualPriority"
	noBorrowLimit          = -1
	gpu                    = 0
	cpu                    = 1
	ownerName              = "owner"
	maxPodsPerJob          = 8
	maxNodesPerCase        = 8
)

// Queue is one ClusterQueue; every queue is in one flat cohort.
type Queue struct {
	Name    string `json:"name"`
	Nominal Vec    `json:"nominal"`
	// BorrowLimit is the borrowingLimit of each resource, and -1 where none is set.
	BorrowLimit Vec `json:"borrowLimit"`
}

// Job is a running job, or the waiting one.
type Job struct {
	Name     string `json:"name"`
	Queue    int    `json:"queue"`
	Priority int    `json:"priority"`
	PerPod   Vec    `json:"perPod"`
	Pods     int    `json:"pods"`
	// Nodes holds the node of each pod; it is empty for the waiting job.
	Nodes []int `json:"nodes,omitempty"`
	// At is the second the job was created and, for a running job, admitted.
	At int `json:"at"`
}

// Total is what the job takes from its queue's quota.
func (j Job) Total() Vec { return j.PerPod.times(j.Pods) }

// Cluster is one state: quotas, nodes, running jobs and the job that waits.
type Cluster struct {
	Seed  uint64 `json:"seed"`
	Index int    `json:"index"`

	// Topology says that Kueue knows the nodes, through a ResourceFlavor with a Topology down to the hostname.
	// Without it the nodes are still there, and only the oracle looks at them.
	Topology    bool `json:"topology"`
	FairSharing bool `json:"fairSharing"`

	Nodes   []Vec   `json:"nodes"`
	Queues  []Queue `json:"queues"`
	Running []Job   `json:"running"`

	Owner Job `json:"owner"`
	// OneNode says that all pods of the waiting job need the same node.
	OneNode bool `json:"oneNode"`

	// The preemption policies of the waiting job's queue.
	WithinQueue  Policy `json:"withinClusterQueue"`
	Reclaim      Policy `json:"reclaimWithinCohort"`
	BorrowWithin Policy `json:"borrowWithinCohort"`
	// Threshold is borrowWithinCohort.maxPriorityThreshold.
	Threshold *int `json:"maxPriorityThreshold,omitempty"`
}

// clone copies the cluster so that a change of the copy leaves the original alone.
func (c *Cluster) clone() Cluster {
	out := *c
	out.Nodes, out.Queues, out.Running = slices.Clone(c.Nodes), slices.Clone(c.Queues), slices.Clone(c.Running)
	for i := range out.Running {
		out.Running[i].Nodes = slices.Clone(out.Running[i].Nodes)
	}
	if c.Threshold != nil {
		t := *c.Threshold
		out.Threshold = &t
	}
	return out
}

// Set is a set of running jobs, one bit each.
type Set uint16

// Has says whether job i is in the set.
func (s Set) Has(i int) bool { return s&(1<<i) != 0 }

// Len is the number of jobs in the set.
func (s Set) Len() int { return bits.OnesCount16(uint16(s)) }

// Names lists the set's jobs in the order of the cluster.
func (c *Cluster) Names(s Set) []string {
	names := []string{}
	for i, j := range c.Running {
		if s.Has(i) {
			names = append(names, j.Name)
		}
	}
	return names
}

// SetOf turns job names into a set.
func (c *Cluster) SetOf(names []string) (Set, error) {
	var s Set
	for _, n := range names {
		found := false
		for i, j := range c.Running {
			if j.Name == n {
				if s.Has(i) {
					return 0, fmt.Errorf("job %q is named twice", n)
				}
				s |= 1 << i
				found = true
			}
		}
		if !found {
			return 0, fmt.Errorf("no running job is named %q", n)
		}
	}
	return s, nil
}

// used returns each queue's usage and each node's free amount once the jobs of gone have left.
func (c *Cluster) used(gone Set) (usage, free []Vec) {
	usage = make([]Vec, len(c.Queues))
	free = slices.Clone(c.Nodes)
	for i, j := range c.Running {
		if gone.Has(i) {
			continue
		}
		usage[j.Queue] = usage[j.Queue].add(j.Total())
		for _, n := range j.Nodes {
			free[n] = free[n].sub(j.PerPod)
		}
	}
	return usage, free
}

// errAboveNominal names the clusters whose answer the documentation leaves to share values, which the oracle does not compute.
var errAboveNominal = errors.New("fair sharing is judged only for a waiting job inside its queue's nominal quota")

// Validate refuses a cluster that could not exist or that the rules do not cover, so that no answer is given about one.
// The generator, the reducer and the replay all ask here, so none of them can take a cluster that another leaves out.
func (c *Cluster) Validate() error {
	if len(c.Queues) == 0 || len(c.Nodes) == 0 || len(c.Nodes) > maxNodesPerCase || len(c.Running) > MaxRunning {
		return errors.New("a cluster needs queues, one to eight nodes and at most ten running jobs")
	}
	if c.Owner.Name != ownerName || len(c.Owner.Nodes) != 0 {
		return errors.New("the waiting job is named owner and holds no node")
	}
	if err := c.validateJobs(); err != nil {
		return err
	}
	for _, q := range c.Queues {
		for r := range q.Nominal {
			if q.Nominal[r] < 0 || q.BorrowLimit[r] < noBorrowLimit {
				return fmt.Errorf("queue %q has a negative quota", q.Name)
			}
		}
	}
	if err := c.validatePolicies(); err != nil {
		return err
	}
	if c.FairSharing && c.BorrowWithin != Never {
		return errors.New("borrowWithinCohort is not allowed with fair sharing")
	}
	if c.Reclaim == Never && c.BorrowWithin != Never {
		return errors.New("borrowWithinCohort needs reclaimWithinCohort")
	}
	usage, free := c.used(0)
	for _, f := range free {
		if !(Vec{}).within(f) {
			return errors.New("a node holds more than it has")
		}
	}
	for i := range c.Queues {
		if !(Vec{}).within(c.available(usage, i)) {
			return fmt.Errorf("queue %q uses more than it may", c.Queues[i].Name)
		}
	}
	if c.FairSharing && !c.ownerIsEntitled() {
		return errAboveNominal
	}
	return nil
}

// validatePolicies refuses a policy that Kueue's API does not take in that field.
// The harness builds its objects without the API server, so nothing after this would refuse one.
func (c *Cluster) validatePolicies() error {
	for _, f := range []struct {
		name  string
		value Policy
		taken []Policy
	}{
		{"withinClusterQueue", c.WithinQueue, []Policy{Never, LowerPriority, LowerOrNewerEq}},
		{"reclaimWithinCohort", c.Reclaim, []Policy{Never, LowerPriority, Any}},
		{"borrowWithinCohort", c.BorrowWithin, []Policy{Never, LowerPriority}},
	} {
		if !slices.Contains(f.taken, f.value) {
			return fmt.Errorf("%s does not take %q", f.name, f.value)
		}
	}
	return nil
}

// ownerIsEntitled says whether the waiting job is inside its queue's own quota.
// Fair sharing is judged only there, because there the documentation says that share values are not compared.
func (c *Cluster) ownerIsEntitled() bool {
	usage, _ := c.used(0)
	need, q := c.Owner.Total(), c.Owner.Queue
	for r := range need {
		if need[r] > 0 && usage[q][r]+need[r] > c.Queues[q].Nominal[r] {
			return false
		}
	}
	return true
}

// validateJobs refuses jobs that name what is not there, or that repeat a name or a second.
func (c *Cluster) validateJobs() error {
	names := map[string]bool{ownerName: true}
	at := map[int]bool{c.Owner.At: true}
	for _, j := range append([]Job{c.Owner}, c.Running...) {
		if j.Queue < 0 || j.Queue >= len(c.Queues) || j.Pods < 1 || j.Pods > maxPodsPerJob ||
			j.PerPod[gpu] < 0 || j.PerPod[cpu] < 0 || j.PerPod == (Vec{}) {
			return fmt.Errorf("job %q names no queue of the cluster or asks for nothing", j.Name)
		}
	}
	for _, j := range c.Running {
		if names[j.Name] || at[j.At] {
			return fmt.Errorf("job %q repeats a name or a second", j.Name)
		}
		names[j.Name], at[j.At] = true, true
		if len(j.Nodes) != j.Pods {
			return fmt.Errorf("job %q has %d pods on %d nodes", j.Name, j.Pods, len(j.Nodes))
		}
		for _, n := range j.Nodes {
			if n < 0 || n >= len(c.Nodes) {
				return fmt.Errorf("job %q is on node %d of %d", j.Name, n, len(c.Nodes))
			}
		}
	}
	return nil
}
