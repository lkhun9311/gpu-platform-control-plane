package reclaimoracle

import (
	"errors"
	"reflect"
	"slices"
	"testing"
)

func TestTheSameSeedGivesTheSameClusters(t *testing.T) {
	differ := 0
	for i := range 300 {
		a, b, other := Generate(7, i), Generate(7, i), Generate(8, i)
		if !reflect.DeepEqual(a, b) || !reflect.DeepEqual(a.Solve(), b.Solve()) {
			t.Fatalf("cluster %d of seed 7 came out twice in two ways", i)
		}
		other.Seed = a.Seed
		if !reflect.DeepEqual(a, other) {
			differ++
		}
	}
	if differ < 290 {
		t.Errorf("only %d of 300 clusters change with the seed", differ)
	}
}

// TestTheClustersCoverWhatTheReportCounts keeps a change of the generator from emptying a part of the comparison without a word.
func TestTheClustersCoverWhatTheReportCounts(t *testing.T) {
	seen := map[string]int{}
	for i := range 2000 {
		c := Generate(1, i)
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
		if c.serves(0, true) {
			t.Fatalf("cluster %d has nothing to wait for", i)
		}
		for name, on := range map[string]bool{
			"topology": c.Topology, "no topology": !c.Topology, "fair sharing": c.FairSharing, "one node": c.OneNode,
			"borrowWithinCohort": c.BorrowWithin != Never, "threshold": c.Threshold != nil, "two resources": c.Owner.PerPod[cpu] > 0,
			"three queues": len(c.Queues) == 3, "solvable": len(c.Solve()) > 0, "not solvable": len(c.Solve()) == 0,
		} {
			if on {
				seen[name]++
			}
		}
	}
	for name, n := range seen {
		if n < 100 {
			t.Errorf("only %d of 2000 clusters have: %s", n, name)
		}
	}
	if len(seen) != 10 {
		t.Errorf("only %d of 10 parts appear: %v", len(seen), seen)
	}
}

// stops is a scheduler that ends nobody, so every solvable cluster is a missed one.
type stops struct{}

func (stops) Decide(c *Cluster) (Decision, error) {
	if c.serves(0, true) {
		return Decision{Mode: "Fit"}, nil
	}
	return Decision{Mode: "Preempt"}, nil
}

// refuses never admits anybody, so it does not accept the oracle's sets either.
type refuses struct{}

func (refuses) Decide(*Cluster) (Decision, error) { return Decision{Mode: "Preempt"}, nil }

func TestASetTheSchedulerRefusesStopsTheReport(t *testing.T) {
	r, err := Compare(stops{}, 1, 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.Classes[Missed] != r.Solvable || r.Solvable == 0 || r.Classes[Agree] != 200-r.Solvable || len(r.Rows) != r.Solvable {
		t.Errorf("a scheduler that ends nobody misses every solvable cluster, got %+v", r)
	}
	c := study(true, false)
	if _, _, err := Ask(&c, refuses{}); err == nil {
		t.Error("a miss was reported although the scheduler does not accept the set")
	}
	if _, err := Compare(refuses{}, 1, 200, 0); err == nil {
		t.Error("a report was made although the scheduler accepts none of the oracle's sets")
	}
}

// admitsFullSize ends nobody, and admits the waiting job only while the cluster has all the cards it began with.
type admitsFullSize struct{ cards int }

func (a admitsFullSize) Decide(c *Cluster) (Decision, error) {
	cards := 0
	for _, n := range c.Nodes {
		cards += n[gpu]
	}
	if cards == a.cards && c.serves(0, true) {
		return Decision{Mode: ModeFit}, nil
	}
	return Decision{Mode: ModePreempt}, nil
}

func TestAReducedMissIsConfirmedToo(t *testing.T) {
	c, d := study(true, false), admitsFullSize{cards: 8}
	if _, j, err := Ask(&c, d); err != nil || j.Class != Missed {
		t.Fatalf("the cluster itself is a confirmed miss, got %+v, %v", j, err)
	}
	if small, _, _, err := Shrink(c, d); err == nil {
		t.Errorf("a reduced miss was returned although the scheduler does not accept its set: %+v", small)
	}
}

func TestFairSharingIsJudgedOnlyInsideTheNominalQuota(t *testing.T) {
	c := study(true, true)
	if err := c.Validate(); err != nil {
		t.Fatalf("four cards of a quota of four: %v", err)
	}
	c.Queues[0].Nominal, c.Queues[1].Nominal = Vec{3, 0}, Vec{5, 0}
	if err := c.Validate(); !errors.Is(err, errAboveNominal) {
		t.Errorf("four cards of a quota of three: %v", err)
	}
	c.FairSharing = false
	if err := c.Validate(); err != nil {
		t.Errorf("the same without fair sharing: %v", err)
	}
	// What already runs in the queue counts against its quota as well.
	c = study(true, true)
	c.Running[0].Queue = 0
	if err := c.Validate(); !errors.Is(err, errAboveNominal) {
		t.Errorf("four cards beside one that runs, of a quota of four: %v", err)
	}
}

func TestShrinkingKeepsTheDisagreementAndEndsSmall(t *testing.T) {
	shrunk := 0
	for i := range 40 {
		c := Generate(3, i)
		if len(c.Solve()) == 0 {
			continue
		}
		before := c.clone()
		s, _, j, err := Shrink(c, stops{})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(c, before) {
			t.Fatal("shrinking changed the cluster it was given")
		}
		if j.Class != Missed || s.Validate() != nil || len(s.Solve()) == 0 {
			t.Fatalf("cluster %d became %+v, class %s", i, s, j.Class)
		}
		// The least a scheduler that ends nobody can miss is one job of one card.
		if len(s.Running) != 1 || s.Owner.Total() != (Vec{1, 0}) && s.Owner.Total() != (Vec{0, 1}) {
			t.Errorf("cluster %d stopped at %+v", i, s)
		}
		shrunk++
	}
	if shrunk == 0 {
		t.Fatal("no cluster was shrunk")
	}
}

func TestAnImpossibleClusterIsRefused(t *testing.T) {
	for name, breakIt := range map[string]func(c *Cluster){
		"a node holds too much": func(c *Cluster) { c.Nodes[0] = Vec{1, 0} },
		"a queue borrows more than there is": func(c *Cluster) {
			c.Queues[0].Nominal = Vec{}
		},
		"two jobs of one second":   func(c *Cluster) { c.Running[1].At = c.Running[0].At },
		"two jobs of one name":     func(c *Cluster) { c.Running[1].Name = c.Running[0].Name },
		"a pod without a node":     func(c *Cluster) { c.Running[0].Nodes = nil },
		"fair sharing and borrow":  func(c *Cluster) { c.FairSharing, c.BorrowWithin = true, LowerPriority },
		"more jobs than it tries":  func(c *Cluster) { c.Running = slices.Repeat(c.Running, 2) },
		"any of the own queue":     func(c *Cluster) { c.WithinQueue = Any },
		"newer of another queue":   func(c *Cluster) { c.Reclaim = LowerOrNewerEq },
		"any for a borrower":       func(c *Cluster) { c.BorrowWithin = Any },
		"a policy left out":        func(c *Cluster) { c.WithinQueue = "" },
		"the owner runs somewhere": func(c *Cluster) { c.Owner.Nodes = []int{0} },
	} {
		c := study(true, false)
		breakIt(&c)
		if c.Validate() == nil {
			t.Errorf("accepted: %s", name)
		}
	}
}
