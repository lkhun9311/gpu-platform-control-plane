package reclaimoracle

import (
	"cmp"
	"fmt"
	"slices"
)

// Case is a cluster with what Kueue decided and what the oracle says about it.
type Case struct {
	Cluster   Cluster   `json:"cluster"`
	Decision  Decision  `json:"decision"`
	Judgement Judgement `json:"judgement"`
}

// Row is one disagreement of a run; its cluster comes back from Generate with the seed and the index.
type Row struct {
	Index  int      `json:"index"`
	Group  string   `json:"group"`
	Class  Class    `json:"class"`
	Rule   string   `json:"rule,omitempty"`
	Kueue  []string `json:"kueue"`
	Better []string `json:"better,omitempty"`
}

// Report is one run against one release.
type Report struct {
	Kueue    string `json:"kueue"`
	Seed     uint64 `json:"seed"`
	Clusters int    `json:"clusters"`
	// Solvable counts the clusters where some legal set serves the waiting job.
	Solvable int `json:"solvable"`
	// Evicting counts the clusters where Kueue ends somebody.
	Evicting int           `json:"evicting"`
	Classes  map[Class]int `json:"classes"`
	// MissedAboveNominal counts the missed clusters where the job asks for more than its queue's nominal quota without borrowWithinCohort.
	// The page of v0.18.3 did not let such a job end anybody, and the page of v0.21 does within its own queue.
	MissedAboveNominal int `json:"missedAboveNominal"`
	// MissedOnQuota counts the missed clusters that are still missed when Kueue is not told about the nodes.
	// The others are missed for want of a node.
	MissedOnQuota int `json:"missedOnQuota"`
	// Rules counts the broken rules.
	Rules map[string]int `json:"rules"`
	// Groups splits the classes by what Kueue was told: with or without nodes, with or without fair sharing.
	Groups map[string]map[Class]int `json:"groups"`

	Rows    []Row  `json:"-"`
	Reduced []Case `json:"-"`
}

// Group names what Kueue was told about a cluster.
func (c *Cluster) Group() string {
	name := "quota"
	if c.Topology {
		name = "nodes"
	}
	if c.FairSharing {
		name += ", fair sharing"
	}
	return name
}

// Ask has a scheduler decide about a cluster and judges the decision.
// A miss is confirmed with the scheduler before it is reported.
func Ask(c *Cluster, d Decider) (Decision, Judgement, error) {
	got, err := d.Decide(c)
	if err != nil {
		return got, Judgement{}, err
	}
	j, err := c.Judge(got)
	if err == nil && j.Class == Missed {
		err = confirm(c, j, d)
	}
	return got, j, err
}

// Compare asks a scheduler about the clusters of a seed.
// It reduces the first disagreements of each kind, and lists the reduced ones smallest first.
func Compare(d Decider, seed uint64, clusters, reduce int) (*Report, error) {
	r := &Report{Seed: seed, Clusters: clusters, Classes: map[Class]int{}, Rules: map[string]int{}, Groups: map[string]map[Class]int{}}
	taken := map[string]int{}
	for i := range clusters {
		c := Generate(seed, i)
		got, j, err := Ask(&c, d)
		if err != nil {
			return nil, err
		}
		if j.Class == Missed {
			if c.BorrowWithin == Never && c.asksAboveNominal() {
				r.MissedAboveNominal++
			}
			onQuota, err := missedOnQuota(c, d)
			if err != nil {
				return nil, err
			}
			if onQuota {
				r.MissedOnQuota++
			}
		}
		if len(c.Solve()) > 0 {
			r.Solvable++
		}
		if len(got.Targets) > 0 {
			r.Evicting++
		}
		group := c.Group()
		if r.Groups[group] == nil {
			r.Groups[group] = map[Class]int{}
		}
		r.Classes[j.Class]++
		r.Groups[group][j.Class]++
		if j.Class == Agree {
			continue
		}
		if j.Rule != "" {
			r.Rules[j.Rule]++
		}
		r.Rows = append(r.Rows, Row{Index: i, Group: group, Class: j.Class, Rule: j.Rule, Kueue: got.Targets, Better: j.Better})
		kind := group + string(j.Class) + j.Rule
		if taken[kind]++; taken[kind] > reduce {
			continue
		}
		small, sd, sj, err := Shrink(c, d)
		if err != nil {
			return nil, err
		}
		r.Reduced = append(r.Reduced, Case{Cluster: small, Decision: sd, Judgement: sj})
	}
	slices.SortStableFunc(r.Reduced, func(a, b Case) int {
		return cmp.Or(cmp.Compare(a.Judgement.Class, b.Judgement.Class), cmp.Compare(a.Judgement.Rule, b.Judgement.Rule),
			cmp.Compare(a.Cluster.size(), b.Cluster.size()))
	})
	return r, nil
}

// confirm asks the scheduler itself whether the job fits once the set it missed has left.
// A set that the scheduler does not accept either would be an error of the oracle, and no count is given then.
func confirm(c *Cluster, j Judgement, d Decider) error {
	after := c.clone()
	after.Running = slices.DeleteFunc(after.Running, func(r Job) bool { return slices.Contains(j.Better, r.Name) })
	got, err := d.Decide(&after)
	if err != nil {
		return err
	}
	if got.Mode != ModeFit {
		return fmt.Errorf("cluster %d of seed %d: without %v the job still gets %s, so the oracle is wrong", c.Index, c.Seed, j.Better, got.Mode)
	}
	return nil
}

// missedOnQuota says whether a missed cluster stays one without its Topology.
func missedOnQuota(c Cluster, d Decider) (bool, error) {
	c.Topology = false
	got, err := d.Decide(&c)
	if err != nil {
		return false, err
	}
	j, err := c.Judge(got)
	return j.Class == Missed, err
}

func (c *Cluster) asksAboveNominal() bool {
	return !c.Owner.Total().within(c.Queues[c.Owner.Queue].Nominal)
}
