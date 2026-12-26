package reclaimoracle

import (
	"fmt"
	"math/rand/v2"
)

// Generate returns cluster number index of a seed.
// Each cluster has its own random stream, so a run of 100 clusters is the first 100 of a run of 10,000.
// Only clusters where the waiting job really waits are returned.
//
// What Kueue is told and whether a legal set exists are drawn first, and the rest is drawn again until it matches.
// Otherwise two thirds of the clusters would have no solution and one in twenty fair sharing, so the shares in a report
// describe this mix and no fleet.
func Generate(seed uint64, index int) Cluster {
	r := rand.New(rand.NewPCG(seed, uint64(index)))
	topology, fair, solvable := r.IntN(2) == 0, r.IntN(4) == 0, r.IntN(4) > 0
	for {
		c, ok := draw(r, topology, fair)
		if !ok {
			continue
		}
		c.Seed, c.Index = seed, index
		if c.Validate() == nil && !c.serves(0, true) && (len(c.Solve()) > 0) == solvable {
			return c
		}
	}
}

func pick[T any](r *rand.Rand, from ...T) T { return from[r.IntN(len(from))] }

// draw makes one cluster, and says false when its waiting job could never fit.
func draw(r *rand.Rand, topology, fair bool) (Cluster, bool) {
	c := Cluster{
		Topology:     topology,
		FairSharing:  fair,
		OneNode:      r.IntN(2) == 0,
		WithinQueue:  pick(r, Never, LowerPriority, LowerOrNewerEq),
		Reclaim:      pick(r, Any, Any, LowerPriority),
		BorrowWithin: Never,
	}
	twoResources := r.IntN(5) < 2
	if !c.FairSharing && r.IntN(3) == 0 {
		c.BorrowWithin = LowerPriority
		if r.IntN(2) == 0 {
			t := r.IntN(2)
			c.Threshold = &t
		}
	}

	size := Vec{pick(r, 2, 4), 0}
	if twoResources {
		size[cpu] = pick(r, 2, 4)
	}
	c.Nodes = make([]Vec, 1+r.IntN(3))
	var total Vec
	for i := range c.Nodes {
		c.Nodes[i] = size
		total = total.add(size)
	}
	c.Queues = make([]Queue, 2+r.IntN(2))
	for i := range c.Queues {
		c.Queues[i] = Queue{Name: string(rune('a' + i)), BorrowLimit: Vec{noBorrowLimit, noBorrowLimit}}
	}
	for res := range total {
		for range total[res] {
			c.Queues[r.IntN(len(c.Queues))].Nominal[res]++
		}
		if r.IntN(6) == 0 {
			c.Queues[r.IntN(len(c.Queues))].BorrowLimit[res] = r.IntN(3)
		}
	}

	seconds := r.Perm(MaxRunning + 1)
	c.Owner = drawJob(r, twoResources)
	c.Owner.Name, c.Owner.Queue, c.Owner.At = ownerName, 0, seconds[0]
	c.fill(r, twoResources, seconds[1:])
	if !c.Owner.Total().within(total) || (c.FairSharing && !c.ownerIsEntitled()) {
		return c, false
	}
	return c, true
}

func drawJob(r *rand.Rand, twoResources bool) Job {
	j := Job{Priority: pick(r, 0, 0, 1, 2), Pods: pick(r, 1, 1, 1, 2)}
	j.PerPod[gpu] = pick(r, 1, 1, 2, 4)
	if twoResources {
		switch r.IntN(3) {
		case 0:
			j.PerPod[cpu] = 1 + r.IntN(2)
		case 1:
			j.PerPod = Vec{0, 1 + r.IntN(2)}
		}
	}
	return j
}

// fill starts jobs until the cluster is nearly full, each where quota and nodes have room, as Kueue would have admitted them.
func (c *Cluster) fill(r *rand.Rand, twoResources bool, seconds []int) {
	want := 2 + r.IntN(6)
	for tries := 0; len(c.Running) < want && tries < 40; tries++ {
		j := drawJob(r, twoResources)
		j.Queue, j.At = r.IntN(len(c.Queues)), seconds[len(c.Running)]
		j.Name = fmt.Sprintf("%s%d", c.Queues[j.Queue].Name, len(c.Running))
		usage, free := c.used(0)
		if !j.Total().within(c.available(usage, j.Queue)) {
			continue
		}
		for range j.Pods {
			for _, n := range r.Perm(len(free)) {
				if j.PerPod.within(free[n]) {
					free[n] = free[n].sub(j.PerPod)
					j.Nodes = append(j.Nodes, n)
					break
				}
			}
		}
		if len(j.Nodes) == j.Pods {
			c.Running = append(c.Running, j)
		}
	}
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
