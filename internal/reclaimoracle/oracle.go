package reclaimoracle

// The rules below are frozen: they were committed before any Kueue release was asked.
// Each carries the number it has in the table of results/2026-12-26-reclaim-oracle/README.md.

// available is what queue q may still take, borrowing included (rule Q1).
// The cohort is flat and no lendingLimit is set, so the unused quota of every queue can be borrowed.
func (c *Cluster) available(usage []Vec, q int) Vec {
	var left Vec
	for i := range c.Queues {
		left = left.add(c.Queues[i].Nominal).sub(usage[i])
	}
	for r, limit := range c.Queues[q].BorrowLimit {
		if limit != noBorrowLimit {
			left[r] = min(left[r], c.Queues[q].Nominal[r]+limit-usage[q][r])
		}
	}
	return left
}

// quotaFits says whether the waiting job fits the quota (rule Q1), and without borrowing when borrow is false (rule Q2).
// A resource the job does not ask for is not looked at.
func (c *Cluster) quotaFits(usage []Vec, borrow bool) bool {
	need, q := c.Owner.Total(), c.Owner.Queue
	left := c.available(usage, q)
	for r := range need {
		if need[r] == 0 {
			continue
		}
		if need[r] > left[r] || (!borrow && usage[q][r]+need[r] > c.Queues[q].Nominal[r]) {
			return false
		}
	}
	return true
}

// placeable says whether the nodes have room for the waiting job's pods (rule T1).
func (c *Cluster) placeable(free []Vec) bool {
	total := 0
	for _, f := range free {
		room := c.Owner.Pods
		for r, need := range c.Owner.PerPod {
			if need > 0 {
				room = min(room, f[r]/need)
			}
		}
		if room >= c.Owner.Pods {
			return true
		}
		total += room
	}
	return !c.OneNode && total >= c.Owner.Pods
}

// serves says whether the waiting job is admitted once the jobs of gone have left.
// Nodes count only where Kueue knows them.
func (c *Cluster) serves(gone Set, borrow bool) bool {
	usage, free := c.used(gone)
	return c.quotaFits(usage, borrow) && (!c.Topology || c.placeable(free))
}

// placed says whether the waiting job's pods would find nodes, whether or not Kueue knows the nodes.
func (c *Cluster) placed(gone Set) bool {
	_, free := c.used(gone)
	return c.placeable(free)
}

// resourceMask marks resources of a Vec.
type resourceMask [2]bool

// requested marks what the waiting job asks for.
func (c *Cluster) requested() resourceMask {
	return resourceMask{c.Owner.PerPod[gpu] > 0, c.Owner.PerPod[cpu] > 0}
}

// short marks the resources that are the reason the job waits.
// Where quota is not the reason, a node is, and then every requested resource counts.
func (c *Cluster) short() resourceMask {
	usage, _ := c.used(0)
	left, need := c.available(usage, c.Owner.Queue), c.Owner.Total()
	m := resourceMask{need[gpu] > left[gpu], need[cpu] > left[cpu]}
	if m == (resourceMask{}) {
		return c.requested()
	}
	return m
}

func uses(j Job, m resourceMask) bool {
	return m[gpu] && j.PerPod[gpu] > 0 || m[cpu] && j.PerPod[cpu] > 0
}

// overNominal says whether the queue of j is above its nominal quota in a marked resource that j itself uses (rule V3).
func (c *Cluster) overNominal(usage []Vec, j Job, m resourceMask) bool {
	for r := range m {
		if m[r] && j.PerPod[r] > 0 && usage[j.Queue][r] > c.Queues[j.Queue].Nominal[r] {
			return true
		}
	}
	return false
}

// policyAllows applies withinClusterQueue to a job of the same queue (rule V1) and reclaimWithinCohort to any other (rule V2).
func (c *Cluster) policyAllows(j Job) bool {
	p := c.Reclaim
	if j.Queue == c.Owner.Queue {
		p = c.WithinQueue
	}
	switch p {
	case Any:
		return true
	case LowerPriority:
		return j.Priority < c.Owner.Priority
	case LowerOrNewerEq:
		return j.Priority < c.Owner.Priority || (j.Priority == c.Owner.Priority && j.At > c.Owner.At)
	}
	return false
}

// borrowAllows says whether a job of another queue may be ended for a job that then borrows (rule V4).
func (c *Cluster) borrowAllows(j Job) bool {
	return c.BorrowWithin == LowerPriority && j.Priority < c.Owner.Priority &&
		(c.Threshold == nil || j.Priority <= *c.Threshold)
}

// reach returns every set that can be ended one job after another with each step allowed.
// The order matters because a queue is safe from the moment it is back at its nominal quota.
func (c *Cluster) reach(m resourceMask, borrow bool) []Set {
	n := len(c.Running)
	seen := make([]bool, 1<<n)
	seen[0] = true
	sets := []Set{0}
	for at := 0; at < len(sets); at++ {
		s := sets[at]
		usage, _ := c.used(s)
		for i, j := range c.Running {
			next := s | 1<<i
			if s.Has(i) || seen[next] || !uses(j, m) || !c.policyAllows(j) {
				continue
			}
			if j.Queue != c.Owner.Queue && (!c.overNominal(usage, j, m) || (borrow && !c.borrowAllows(j))) {
				continue
			}
			seen[next] = true
			sets = append(sets, next)
		}
	}
	return sets
}

// Solve returns every legal set that serves the waiting job, smallest first.
// It asks more of a victim than the documentation does: the victim must use a resource that is short,
// and its queue must be above nominal in that same resource.
// A solution it reports is therefore one that a narrower reading of the documentation allows as well.
func (c *Cluster) Solve() []Set {
	return c.solve(c.short())
}

func (c *Cluster) solve(m resourceMask) []Set {
	found := make([]bool, 1<<len(c.Running))
	for _, borrow := range []bool{false, true} {
		for _, s := range c.reach(m, borrow) {
			if c.serves(s, borrow) {
				found[s] = true
			}
		}
	}
	sets := []Set{}
	for size := 0; size <= len(c.Running); size++ {
		for s, ok := range found {
			if ok && Set(s).Len() == size {
				sets = append(sets, Set(s))
			}
		}
	}
	return sets
}

// Minimal keeps the sets that contain no other set of the list.
func Minimal(sets []Set) []Set {
	least := []Set{}
	for _, s := range sets {
		keep := true
		for _, t := range sets {
			if t != s && t&s == t {
				keep = false
			}
		}
		if keep {
			least = append(least, s)
		}
	}
	return least
}
