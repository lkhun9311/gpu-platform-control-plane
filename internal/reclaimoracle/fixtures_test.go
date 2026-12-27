package reclaimoracle

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// one is a running job of one pod.
func one(name string, queue, prio, cards, cpus, node, at int) Job {
	return Job{Name: name, Queue: queue, Priority: prio, PerPod: Vec{cards, cpus}, Pods: 1, Nodes: []int{node}, At: at}
}

func queue(name string, cards, cpus int) Queue {
	return Queue{Name: name, Nominal: Vec{cards, cpus}, BorrowLimit: Vec{noBorrowLimit, noBorrowLimit}}
}

func waiting(prio, cards, cpus, at int) Job {
	return Job{Name: ownerName, Priority: prio, PerPod: Vec{cards, cpus}, Pods: 1, At: at}
}

// study is the loan of results/2026-12-24-scheduling-policies: eight one-card jobs of x on two nodes, four of the cards y's.
func study(topology, fair bool) Cluster {
	c := Cluster{
		Topology: topology, FairSharing: fair, OneNode: true,
		Nodes:       []Vec{{4, 0}, {4, 0}},
		Queues:      []Queue{queue("y", 4, 0), queue("x", 4, 0)},
		Owner:       waiting(0, 4, 0, 100),
		WithinQueue: LowerPriority, Reclaim: Any, BorrowWithin: Never,
	}
	for i := range 8 {
		c.Running = append(c.Running, one("x"+string(rune('1'+i)), 1, 0, 1, 0, i%2, i))
	}
	return c
}

// verdict is one decision and the judgement written down for it by hand.
type verdict struct {
	mode    string
	targets string
	class   Class
	rule    string
}

type fixture struct {
	name string
	// why derives the answer from the rules, for a reader who wants to check it without running anything.
	why     string
	cluster Cluster
	// least is every serving set that contains no other, written by hand, each with its jobs in the order of the cluster.
	least    []string
	verdicts []verdict
}

func fixtures() []fixture {
	threshold := 0
	limited := queue("a", 2, 0)
	limited.BorrowLimit[gpu] = 1
	oneLarge := study(true, false)
	oneLarge.Running = []Job{{Name: "x1", Queue: 1, PerPod: Vec{4, 0}, Pods: 2, Nodes: []int{0, 1}, At: 1}}
	spread := study(true, false)
	spread.Owner.PerPod, spread.Owner.Pods = Vec{2, 0}, 2
	spread.OneNode = false
	spread.Running = []Job{one("x1", 1, 0, 3, 0, 0, 1), one("x2", 1, 0, 1, 0, 0, 2), one("x3", 1, 0, 3, 0, 1, 3), one("x4", 1, 0, 1, 0, 1, 4)}
	together := spread.clone()
	together.OneNode = true

	base := Cluster{WithinQueue: Never, Reclaim: Any, BorrowWithin: Never}
	with := func(f func(c *Cluster)) Cluster {
		c := base.clone()
		f(&c)
		return c
	}
	return []fixture{
		{
			name:    "the study with rack placement",
			why:     "x may lose four cards before it is back at its own four; only the four jobs of one node make room for a four-card pod",
			cluster: study(true, false),
			least:   []string{"x1 x3 x5 x7", "x2 x4 x6 x8"},
			verdicts: []verdict{
				{"Preempt", "", Missed, ""},
				{"Preempt", "x1 x3 x5 x7", Agree, ""},
				{"Preempt", "x1 x2 x3 x4", BrokenRule, RuleUnserved},
				{"Preempt", "x1 x2 x3 x5 x7", BrokenRule, RuleNominal},
			},
		},
		{
			name:     "the study with rack placement and fair sharing",
			why:      "y asks for its own quota, so share values are not compared and the answer is the one without fair sharing",
			cluster:  study(true, true),
			least:    []string{"x1 x3 x5 x7", "x2 x4 x6 x8"},
			verdicts: []verdict{{"Preempt", "", Missed, ""}},
		},
		{
			name:    "the study with quota only",
			why:     "any four of the eight free the quota, which is 70 sets, and two of those free a node",
			cluster: study(false, false),
			least:   nil, // Checked by TestTheStudyHasSeventyQuotaSets.
			verdicts: []verdict{
				{"Preempt", "x5 x6 x7 x8", QuotaBlind, ""},
				{"Preempt", "x2 x4 x6 x8", Agree, ""},
				{"Preempt", "", Missed, ""},
			},
		},
		{
			name:     "the study with one large loan",
			why:      "the one job holds all eight cards and x is above its four, so it goes whole",
			cluster:  oneLarge,
			least:    []string{"x1"},
			verdicts: []verdict{{"Preempt", "x1", Agree, ""}, {"Preempt", "", Missed, ""}},
		},
		{
			name:    "two pods that may stand apart",
			why:     "one three-card job makes room for one pod only; x then holds five cards, above its four, so a second job may go: the other three-card job, or the one-card job of the same node",
			cluster: spread,
			least:   []string{"x1 x3", "x1 x2", "x3 x4"},
			verdicts: []verdict{
				{"Preempt", "x1 x3", Costlier, ""},
				{"Preempt", "x1 x2", Agree, ""},
			},
		},
		{
			name:    "two pods that need one node",
			why:     "the same state, but one node has to hold four cards for them, so both jobs of a node leave",
			cluster: together,
			least:   []string{"x1 x2", "x3 x4"},
			verdicts: []verdict{
				{"Preempt", "x1 x3", BrokenRule, RuleUnserved},
				{"Preempt", "x3 x4", Agree, ""},
			},
		},
		{
			name: "a queue at its nominal quota is safe",
			why:  "a asks for more than its own card and b only uses its own, so nobody may be ended",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{2, 0}}, []Queue{queue("a", 1, 0), queue("b", 1, 0)}
				c.Running = []Job{one("b1", 1, 0, 1, 0, 0, 1)}
				c.Owner = waiting(2, 2, 0, 5)
				c.BorrowWithin = LowerPriority
			}),
			least: []string{},
			verdicts: []verdict{
				{"NoFit", "", Agree, ""},
				{"Preempt", "b1", BrokenRule, RuleNominal},
			},
		},
		{
			name: "reclaim only from lower priority",
			why:  "b2 has the owner's priority, so of the two borrowed cards only b1's may be taken back",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{2, 0}}, []Queue{queue("a", 2, 0), queue("b", 0, 0)}
				c.Running = []Job{one("b1", 1, 0, 1, 0, 0, 1), one("b2", 1, 1, 1, 0, 0, 2)}
				c.Owner = waiting(1, 1, 0, 5)
				c.Reclaim = LowerPriority
			}),
			least: []string{"b1"},
			verdicts: []verdict{
				{"Preempt", "b1", Agree, ""},
				{"Preempt", "b2", BrokenRule, RulePolicy},
			},
		},
		{
			name: "the same queue, lower or newer",
			why:  "a1 is as important and older than the owner, a2 is as important and newer, a3 is more important",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{3, 0}}, []Queue{queue("a", 3, 0)}
				c.Running = []Job{one("a1", 0, 1, 1, 0, 0, 1), one("a2", 0, 1, 1, 0, 0, 9), one("a3", 0, 2, 1, 0, 0, 8)}
				c.Owner = waiting(1, 1, 0, 5)
				c.WithinQueue = LowerOrNewerEq
			}),
			least: []string{"a2"},
			verdicts: []verdict{
				{"Preempt", "a1", BrokenRule, RulePolicy},
				{"Preempt", "a3", BrokenRule, RulePolicy},
				{"Preempt", "", Missed, ""},
			},
		},
		{
			name: "borrowing while ending others needs borrowWithinCohort",
			why:  "a has one card and asks for two, so ending b1 would make a borrow, which only borrowWithinCohort allows",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{2, 0}}, []Queue{queue("a", 1, 0), queue("b", 1, 0)}
				c.Running = []Job{one("b1", 1, 0, 2, 0, 0, 1)}
				c.Owner = waiting(2, 2, 0, 5)
			}),
			least:    []string{},
			verdicts: []verdict{{"Preempt", "b1", BrokenRule, RuleBorrow}, {"NoFit", "", Agree, ""}},
		},
		{
			name: "the priority threshold of borrowWithinCohort",
			why:  "b1 and c1 each hold two cards where their queue has one, and either would do for a, which borrows one; b1 is above the threshold",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{4, 0}}, []Queue{queue("a", 1, 0), queue("b", 1, 0), queue("c", 1, 0), queue("d", 1, 0)}
				c.Running = []Job{one("b1", 1, 1, 2, 0, 0, 1), one("c1", 2, 0, 2, 0, 0, 2)}
				c.Owner = waiting(2, 2, 0, 5)
				c.BorrowWithin, c.Threshold = LowerPriority, &threshold
			}),
			least:    []string{"c1"},
			verdicts: []verdict{{"Preempt", "c1", Agree, ""}, {"Preempt", "b1", BrokenRule, RuleBorrow}},
		},
		{
			name: "above the threshold is out of reach for a borrower",
			why:  "b holds two of its one card, but b1 has priority 1 and the threshold is 0",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{2, 0}}, []Queue{queue("a", 1, 0), queue("b", 1, 0)}
				c.Running = []Job{one("b1", 1, 1, 2, 0, 0, 1)}
				c.Owner = waiting(2, 2, 0, 5)
				c.BorrowWithin, c.Threshold = LowerPriority, &threshold
			}),
			least:    []string{},
			verdicts: []verdict{{"Preempt", "b1", BrokenRule, RuleBorrow}},
		},
		{
			name: "which borrower goes first decides what can be freed",
			why:  "b is at 4 of 2 cards; b1 then b2 bring it to its quota with two cards free, and b3 after one of them frees three",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{4, 0}}, []Queue{queue("a", 2, 0), queue("b", 2, 0)}
				c.Running = []Job{one("b1", 1, 0, 1, 0, 0, 1), one("b2", 1, 0, 1, 0, 0, 2), one("b3", 1, 0, 2, 0, 0, 0)}
				c.Owner = waiting(1, 3, 0, 5)
				c.BorrowWithin = LowerPriority
			}),
			least: []string{"b1 b3", "b2 b3"},
			verdicts: []verdict{
				{"Preempt", "", Missed, ""},
				{"Preempt", "b2 b3", Agree, ""},
				{"Preempt", "b1 b2 b3", BrokenRule, RuleNominal},
			},
		},
		{
			name: "a borrowing limit",
			why:  "a may hold three cards and has one running, so it can take two and not the three it asks for until a1 leaves",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{4, 0}}, []Queue{limited, queue("b", 2, 0)}
				c.Running = []Job{one("a1", 0, 0, 1, 0, 0, 1)}
				c.Owner = waiting(1, 3, 0, 5)
				c.WithinQueue = LowerPriority
			}),
			least:    []string{"a1"},
			verdicts: []verdict{{"Preempt", "a1", Agree, ""}},
		},
		{
			name: "borrowed CPUs do not open a queue's own cards",
			why:  "b holds its own card and a borrowed CPU, c a borrowed card; the owner needs both, and b1 asks for cards only, where b is not above its quota",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{2, 1}}, []Queue{queue("a", 1, 1), queue("b", 1, 0), queue("c", 0, 0)}
				c.Running = []Job{one("b1", 1, 0, 1, 0, 0, 2), one("b2", 1, 0, 0, 1, 0, 1), one("c1", 2, 0, 1, 0, 0, 0)}
				c.Owner = waiting(0, 1, 1, 5)
			}),
			least: []string{"b2 c1"},
			verdicts: []verdict{
				{"Preempt", "b1 b2", BrokenRule, RuleNominal},
				{"Preempt", "b2 c1", Agree, ""},
			},
		},
		{
			name: "own job and a loan together",
			why:  "a has two cards and uses one, so a1 has to leave for the owner to stay inside them, and one card is still missing until b1 leaves",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{3, 0}}, []Queue{queue("a", 2, 0), queue("b", 1, 0)}
				c.Running = []Job{one("a1", 0, 0, 1, 0, 0, 1), one("b1", 1, 0, 2, 0, 0, 2)}
				c.Owner = waiting(1, 2, 0, 5)
				c.WithinQueue = LowerPriority
			}),
			least: []string{"a1 b1"},
			verdicts: []verdict{
				{"Preempt", "a1 b1", Agree, ""},
				{"Preempt", "", Missed, ""},
			},
		},
		{
			name: "one more than needed",
			why:  "one card is asked for and either job frees it, b2 with the lower priority",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{3, 0}}, []Queue{queue("a", 3, 0), queue("b", 0, 0)}
				c.Running = []Job{one("b1", 1, 1, 1, 0, 0, 1), one("b2", 1, 0, 2, 0, 0, 2)}
				c.Owner = waiting(1, 1, 0, 5)
			}),
			least: []string{"b1", "b2"},
			verdicts: []verdict{
				{"Preempt", "b1 b2", BrokenRule, RuleMinimal},
				{"Preempt", "b1", Agree, ""}, // Fewer cards but a higher priority: neither set beats the other.
				{"Preempt", "b2", Agree, ""},
				{"Fit", "", OracleWrong, ""},
			},
		},
		{
			name: "one more than a borrower needs",
			why:  "a may end lower priorities while it borrows, so b2 alone makes room for the owner above a's quota and a1 could have stayed",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{4, 0}}, []Queue{queue("a", 2, 0), queue("b", 2, 0)}
				c.Running = []Job{one("a1", 0, 0, 1, 0, 0, 1), one("b1", 1, 0, 1, 0, 0, 2), one("b2", 1, 0, 2, 0, 0, 3)}
				c.Owner = waiting(1, 2, 0, 5)
				c.WithinQueue, c.BorrowWithin = LowerPriority, LowerPriority
			}),
			least: []string{"b2", "a1 b1"},
			verdicts: []verdict{
				{"Preempt", "a1 b2", BrokenRule, RuleMinimal},
				{"Preempt", "b2", Agree, ""},
			},
		},
		{
			name: "a borrower that may not end an equal",
			why:  "b1 alone makes room above a's quota, but its priority is not lower, so a1 has to leave as well and the owner stays inside",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{3, 0}}, []Queue{queue("a", 2, 0), queue("b", 1, 0)}
				c.Running = []Job{one("a1", 0, 0, 1, 0, 0, 1), one("b1", 1, 1, 2, 0, 0, 2)}
				c.Owner = waiting(1, 2, 0, 5)
				c.WithinQueue, c.BorrowWithin = LowerPriority, LowerPriority
			}),
			least:    []string{"a1 b1"},
			verdicts: []verdict{{"Preempt", "a1 b1", Agree, ""}},
		},
		{
			name: "one more than a borrower needs, of its own queue alone",
			why:  "no other queue is above its quota, so the search may borrow, and either job of a makes room",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{5, 0}}, []Queue{queue("a", 3, 0), queue("b", 1, 0), queue("c", 1, 0)}
				c.Running = []Job{one("a1", 0, 0, 1, 0, 0, 1), one("a2", 0, 0, 1, 0, 0, 2), one("b1", 1, 0, 1, 0, 0, 3)}
				c.Owner = waiting(1, 3, 0, 5)
				c.WithinQueue = LowerPriority
			}),
			least:    []string{"a1", "a2"},
			verdicts: []verdict{{"Preempt", "a1 a2", BrokenRule, RuleMinimal}},
		},
		{
			name: "the search that may not borrow comes first",
			why:  "b is above its quota and a below, so the documentation searches without borrowing first, where a1 and a2 are both needed; one of them is a cheaper answer and no broken rule",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{6, 0}}, []Queue{queue("a", 3, 0), queue("b", 1, 0), queue("c", 2, 0)}
				c.Running = []Job{one("a1", 0, 0, 1, 0, 0, 1), one("a2", 0, 0, 1, 0, 0, 2), one("b1", 1, 0, 2, 0, 0, 3)}
				c.Owner = waiting(1, 3, 0, 5)
				c.WithinQueue = LowerPriority
			}),
			least:    []string{"a1", "a2"},
			verdicts: []verdict{{"Preempt", "a1 a2", Costlier, ""}},
		},
		{
			name: "a full queue has no search without borrowing",
			why:  "b is above its quota, but a uses all of its own, so the documentation searches a's jobs alone and lets the owner borrow, where one of them is enough",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{5, 0}}, []Queue{queue("a", 2, 0), queue("b", 1, 0), queue("c", 2, 0)}
				c.Running = []Job{one("a1", 0, 0, 1, 0, 0, 1), one("a2", 0, 0, 1, 0, 0, 2), one("b1", 1, 0, 2, 0, 0, 3)}
				c.Owner = waiting(1, 2, 0, 5)
				c.WithinQueue = LowerPriority
			}),
			least:    []string{"a1", "a2"},
			verdicts: []verdict{{"Preempt", "a1 a2", BrokenRule, RuleMinimal}},
		},
		{
			name: "a larger job of the same priority",
			why:  "either job frees the card, and b2 loses twice as many",
			cluster: with(func(c *Cluster) {
				c.Nodes, c.Queues = []Vec{{3, 0}}, []Queue{queue("a", 3, 0), queue("b", 0, 0)}
				c.Running = []Job{one("b1", 1, 0, 1, 0, 0, 1), one("b2", 1, 0, 2, 0, 0, 2)}
				c.Owner = waiting(1, 1, 0, 5)
			}),
			least:    []string{"b1", "b2"},
			verdicts: []verdict{{"Preempt", "b2", Costlier, ""}, {"Preempt", "b1", Agree, ""}},
		},
	}
}

func sorted(sets []string) []string {
	out := []string{}
	for _, s := range sets {
		jobs := strings.Fields(s)
		slices.Sort(jobs)
		out = append(out, strings.Join(jobs, " "))
	}
	slices.Sort(out)
	return out
}

func TestFixturesHaveTheAnswersWrittenByHand(t *testing.T) {
	for _, f := range fixtures() {
		t.Run(f.name, func(t *testing.T) {
			if err := f.cluster.Validate(); err != nil {
				t.Fatal(err)
			}
			if f.least != nil {
				got := []string{}
				for _, s := range Minimal(f.cluster.Solve()) {
					got = append(got, strings.Join(f.cluster.Names(s), " "))
				}
				if got, want := sorted(got), sorted(f.least); !reflect.DeepEqual(got, want) {
					t.Errorf("serving sets %q, by hand %q: %s", got, want, f.why)
				}
			}
			for _, v := range f.verdicts {
				j, err := f.cluster.Judge(Decision{Mode: v.mode, Targets: strings.Fields(v.targets)})
				if err != nil {
					t.Fatal(err)
				}
				if j.Class != v.class || j.Rule != v.rule {
					t.Errorf("%s %q is %s %s, by hand %s %s: %s", v.mode, v.targets, j.Class, j.Rule, v.class, v.rule, f.why)
				}
			}
		})
	}
}

func TestTheStudyHasSeventyQuotaSets(t *testing.T) {
	c := study(false, false)
	least := Minimal(c.Solve())
	onOneNode := 0
	for _, s := range least {
		if s.Len() != 4 {
			t.Errorf("%v is not four jobs", c.Names(s))
		}
		if c.placed(s) {
			onOneNode++
		}
	}
	if len(least) != 70 || onOneNode != 2 {
		t.Errorf("%d sets of which %d free a node; eight choose four is 70, and two of them are a node's jobs", len(least), onOneNode)
	}
}
