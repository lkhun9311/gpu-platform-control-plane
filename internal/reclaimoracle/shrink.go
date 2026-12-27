package reclaimoracle

import (
	"cmp"
	"slices"
)

// Shrink makes a cluster smaller for as long as the decision about it stays in the same class, under the same rule,
// and with a better set where there was one, so that a reader still sees what should have happened instead.
// Every cluster on the way is asked about as the first one was, so a reduced miss is confirmed with the scheduler too.
// A set that the scheduler refuses ends the reduction with an error, because the oracle is then wrong.
// The result is smallest in this sense: no single step of steps, and no two unit steps together, keep the disagreement.
func Shrink(c Cluster, d Decider) (Cluster, Decision, Judgement, error) {
	got, want, err := Ask(&c, d)
	if err != nil {
		return c, got, want, err
	}
	best := want
	for {
		smaller := false
		for _, s := range c.steps() {
			if s.size() >= c.size() || s.Validate() != nil || s.serves(0, true) {
				continue
			}
			sd, sj, err := Ask(&s, d)
			if err != nil {
				return c, got, best, err
			}
			if sj.Class == want.Class && sj.Rule == want.Rule && (len(sj.Better) > 0) == (len(want.Better) > 0) {
				c, got, best, smaller = s, sd, sj, true
				break
			}
		}
		if !smaller {
			return c, got, best, nil
		}
	}
}

// size orders clusters for a reader: fewer jobs first, then fewer queues, nodes and settings, then smaller numbers.
func (c *Cluster) size() int {
	n := 10000*len(c.Running) + 3000*len(c.Queues) + 1000*len(c.Nodes)
	for _, on := range []bool{c.Topology, c.FairSharing, c.OneNode, c.WithinQueue != Never, c.Reclaim != Any, c.BorrowWithin != Never, c.Threshold != nil} {
		if on {
			n += 300
		}
	}
	for _, q := range c.Queues {
		n += q.Nominal[gpu] + q.Nominal[cpu]
		for _, l := range q.BorrowLimit {
			if l != noBorrowLimit {
				n += 100
			}
		}
	}
	for _, v := range c.Nodes {
		n += v[gpu] + v[cpu]
	}
	for _, j := range append([]Job{c.Owner}, c.Running...) {
		n += 10*j.Pods + j.PerPod[gpu] + j.PerPod[cpu] + j.Priority + j.At
	}
	return n
}

// steps lists the clusters one step below this one, large steps first.
func (c *Cluster) steps() []Cluster {
	var out []Cluster
	change := func(f func(*Cluster)) {
		n := c.clone()
		f(&n)
		out = append(out, n)
	}
	for i := range c.Running {
		change(func(n *Cluster) { n.Running = slices.Delete(n.Running, i, i+1) })
	}
	for q := range c.Queues {
		if q != c.Owner.Queue && !slices.ContainsFunc(c.Running, func(j Job) bool { return j.Queue == q }) {
			change(func(n *Cluster) { n.dropQueue(q) })
		}
	}
	for i := range c.Nodes {
		if !slices.ContainsFunc(c.Running, func(j Job) bool { return slices.Contains(j.Nodes, i) }) {
			change(func(n *Cluster) { n.dropNode(i) })
		}
	}
	// A job often holds up the state only by filling it, so it also leaves together with the room it took.
	for i := range c.Running {
		for q := range c.Queues {
			change(func(n *Cluster) {
				n.shed(i, q, n.Running[i].PerPod, n.Running[i].Pods)
				n.Running = slices.Delete(n.Running, i, i+1)
			})
			for _, unit := range []Vec{{1, 0}, {0, 1}} {
				change(func(n *Cluster) {
					n.shed(i, q, unit, n.Running[i].Pods)
					n.Running[i].PerPod = n.Running[i].PerPod.sub(unit)
				})
			}
			if c.Running[i].Pods > 1 {
				change(func(n *Cluster) {
					j := &n.Running[i]
					slices.Reverse(j.Nodes)
					n.shed(i, q, j.PerPod, 1)
					j.Nodes, j.Pods = j.Nodes[1:], j.Pods-1
				})
			}
		}
	}
	// The waiting job asks for less together with its own queue's quota, or it would simply fit.
	own := c.Owner.Queue
	change(func(n *Cluster) {
		n.Owner.Pods--
		n.Queues[own].Nominal = n.Queues[own].Nominal.sub(n.Owner.PerPod)
	})
	for _, unit := range []Vec{{1, 0}, {0, 1}} {
		change(func(n *Cluster) {
			n.Owner.PerPod = n.Owner.PerPod.sub(unit)
			n.Queues[own].Nominal = n.Queues[own].Nominal.sub(unit.times(n.Owner.Pods))
		})
	}
	for q := range c.Queues {
		for p := range c.Queues {
			if p != q && q != c.Owner.Queue {
				change(func(n *Cluster) { n.joinQueues(q, p) })
			}
		}
	}
	change(func(n *Cluster) { n.mergeNodes() })
	change(func(n *Cluster) { n.dropResource(cpu) })
	change(func(n *Cluster) { n.Topology = false })
	change(func(n *Cluster) { n.FairSharing = false })
	change(func(n *Cluster) { n.OneNode = false })
	change(func(n *Cluster) { n.WithinQueue = Never })
	change(func(n *Cluster) { n.Reclaim = Any })
	change(func(n *Cluster) { n.BorrowWithin, n.Threshold = Never, nil })
	change(func(n *Cluster) { n.Threshold = nil })
	for q := range c.Queues {
		for r := range c.Queues[q].BorrowLimit {
			change(func(n *Cluster) { n.Queues[q].BorrowLimit[r] = noBorrowLimit })
		}
	}
	change(func(n *Cluster) { n.closeUpSeconds() })
	units := c.unitSteps()
	for _, a := range units {
		change(a)
	}
	for i, a := range units {
		for _, b := range units[i:] {
			change(func(n *Cluster) { a(n); b(n) })
		}
	}
	return out
}

// unitSteps lists the changes that lower one number by one.
func (c *Cluster) unitSteps() []func(*Cluster) {
	var units []func(*Cluster)
	lower := func(v func(*Cluster) *int) {
		if *v(c) > 0 {
			units = append(units, func(n *Cluster) { *v(n)-- })
		}
	}
	for r := range ResourceNames {
		for i := range c.Running {
			lower(func(n *Cluster) *int { return &n.Running[i].PerPod[r] })
		}
		for i := range c.Queues {
			lower(func(n *Cluster) *int { return &n.Queues[i].Nominal[r] })
		}
		for i := range c.Nodes {
			lower(func(n *Cluster) *int { return &n.Nodes[i][r] })
		}
		lower(func(n *Cluster) *int { return &n.Owner.PerPod[r] })
	}
	for i := range c.Running {
		lower(func(n *Cluster) *int { return &n.Running[i].Priority })
		if c.Running[i].Pods > 1 {
			units = append(units, func(n *Cluster) {
				if j := &n.Running[i]; j.Pods > 1 {
					j.Pods--
					j.Nodes = j.Nodes[:j.Pods]
				}
			})
		}
	}
	lower(func(n *Cluster) *int { return &n.Owner.Priority })
	lower(func(n *Cluster) *int { return &n.Owner.Pods })
	return units
}

// shed takes the room of the first pods of job i away from their nodes and from the quota of queue q.
// It may leave a number below zero, which Validate refuses.
func (c *Cluster) shed(i, q int, perPod Vec, pods int) {
	for _, n := range c.Running[i].Nodes[:pods] {
		c.Nodes[n] = c.Nodes[n].sub(perPod)
	}
	c.Queues[q].Nominal = c.Queues[q].Nominal.sub(perPod.times(pods))
}

// joinQueues moves the jobs and the quota of queue q to queue p.
func (c *Cluster) joinQueues(q, p int) {
	c.Queues[p].Nominal = c.Queues[p].Nominal.add(c.Queues[q].Nominal)
	for i := range c.Running {
		if c.Running[i].Queue == q {
			c.Running[i].Queue = p
		}
	}
	c.dropQueue(q)
}

func (c *Cluster) dropQueue(q int) {
	c.Queues = slices.Delete(c.Queues, q, q+1)
	if c.Owner.Queue > q {
		c.Owner.Queue--
	}
	for i := range c.Running {
		if c.Running[i].Queue > q {
			c.Running[i].Queue--
		}
	}
}

func (c *Cluster) dropNode(gone int) {
	c.Nodes = slices.Delete(c.Nodes, gone, gone+1)
	for i := range c.Running {
		for p, n := range c.Running[i].Nodes {
			if n > gone {
				c.Running[i].Nodes[p]--
			}
		}
	}
}

func (c *Cluster) mergeNodes() {
	var sum Vec
	for _, v := range c.Nodes {
		sum = sum.add(v)
	}
	c.Nodes = []Vec{sum}
	for i := range c.Running {
		for p := range c.Running[i].Nodes {
			c.Running[i].Nodes[p] = 0
		}
	}
}

func (c *Cluster) dropResource(r int) {
	for i := range c.Queues {
		c.Queues[i].Nominal[r], c.Queues[i].BorrowLimit[r] = 0, noBorrowLimit
	}
	for i := range c.Nodes {
		c.Nodes[i][r] = 0
	}
	for i := range c.Running {
		c.Running[i].PerPod[r] = 0
	}
	c.Owner.PerPod[r] = 0
}

// closeUpSeconds keeps the order of the jobs and removes the gaps between them.
func (c *Cluster) closeUpSeconds() {
	jobs := make([]*Job, 0, 1+len(c.Running))
	jobs = append(jobs, &c.Owner)
	for i := range c.Running {
		jobs = append(jobs, &c.Running[i])
	}
	slices.SortFunc(jobs, func(a, b *Job) int { return cmp.Compare(a.At, b.At) })
	for i, j := range jobs {
		j.At = i
	}
}
