package reclaimoracle

import "slices"

// Class names how a decision compares with the oracle.
type Class string

// The classes, in the order they are tried.
const (
	// OracleWrong means that Kueue and the oracle do not even agree that the job has to wait, so nothing else is judged.
	OracleWrong Class = "oracle-wrong"
	// BrokenRule means that a documented rule does not hold for the decision.
	BrokenRule Class = "broken-rule"
	// Missed means that nobody was ended although a legal set would have served the job.
	Missed Class = "missed"
	// QuotaBlind means that the ended jobs freed quota and no node, while another legal set would have freed both.
	// It is no defect: without a Topology Kueue is not told about nodes.
	QuotaBlind Class = "quota-blind"
	// Costlier means that another legal set asks for no more in any respect and for less in one.
	Costlier Class = "costlier"
	// Agree is everything else.
	Agree Class = "agree"
)

// Classes lists every class in the order of a report.
var Classes = []Class{OracleWrong, BrokenRule, Missed, Costlier, QuotaBlind, Agree}

// The documented rules a decision can break.
const (
	RulePolicy   = "policy"    // V1, V2: the policy does not allow a victim.
	RuleNominal  = "nominal"   // V3: a victim's queue was not above nominal quota in a resource both jobs need.
	RuleBorrow   = "borrowing" // V4: jobs of other queues were ended for a job that then borrows, without borrowWithinCohort.
	RuleUnserved = "unserved"  // S1: the waiting job still does not fit.
	RuleMinimal  = "minimal"   // S2: a victim could be left running.
)

// Kueue's words for what it decided; Preempt with no target means that it found nobody to end.
const (
	ModeFit     = "Fit"
	ModePreempt = "Preempt"
	ModeNoFit   = "NoFit"
)

// Decision is what a Kueue release decided.
type Decision struct {
	// Mode is one of the words above.
	Mode    string   `json:"mode"`
	Targets []string `json:"targets"`
	Error   string   `json:"error,omitempty"`
}

// Judgement compares one decision with the oracle.
type Judgement struct {
	Class Class  `json:"class"`
	Rule  string `json:"rule,omitempty"`
	// Better is a set the oracle prefers, where there is one.
	Better []string `json:"better,omitempty"`
}

// Judge compares a decision with every legal set.
func (c *Cluster) Judge(d Decision) (Judgement, error) {
	victims, err := c.SetOf(d.Targets)
	if err != nil {
		return Judgement{}, err
	}
	if c.serves(0, true) || d.Mode == ModeFit {
		if c.serves(0, true) && d.Mode == ModeFit && victims == 0 {
			return Judgement{Class: Agree}, nil
		}
		return Judgement{Class: OracleWrong}, nil
	}
	legal := c.Solve()
	if victims == 0 {
		if len(legal) == 0 {
			return Judgement{Class: Agree}, nil
		}
		return Judgement{Class: Missed, Better: c.Names(legal[0])}, nil
	}
	if rule := c.brokenRule(victims); rule != "" {
		j := Judgement{Class: BrokenRule, Rule: rule}
		if len(legal) > 0 {
			j.Better = c.Names(legal[0])
		}
		return j, nil
	}
	if !c.placed(victims) {
		for _, s := range legal {
			if c.placed(s) {
				return Judgement{Class: QuotaBlind, Better: c.Names(s)}, nil
			}
		}
	}
	for _, s := range legal {
		if c.cheaper(s, victims) {
			return Judgement{Class: Costlier, Better: c.Names(s)}, nil
		}
	}
	return Judgement{Class: Agree}, nil
}

// brokenRule returns the first documented rule that ending the victims breaks.
// It reads the documentation as widely as its words allow: a victim's queue may be above nominal in any requested resource.
func (c *Cluster) brokenRule(victims Set) string {
	crosses, borrowersOnly := false, true
	for i, j := range c.Running {
		if !victims.Has(i) {
			continue
		}
		if !c.policyAllows(j) {
			return RulePolicy
		}
		if j.Queue != c.Owner.Queue {
			crosses = true
			borrowersOnly = borrowersOnly && c.borrowAllows(j)
		}
	}
	if !slices.Contains(c.reach(c.requested(), false), victims) {
		return RuleNominal
	}
	if !c.serves(victims, true) {
		return RuleUnserved
	}
	borrows := !c.serves(victims, false)
	if borrows && crosses && !borrowersOnly {
		return RuleBorrow
	}
	for i := range c.Running {
		rest := victims &^ (1 << i)
		if victims.Has(i) && c.serves(rest, borrows || c.mayBorrow(rest)) {
			return RuleMinimal
		}
	}
	return ""
}

// mayBorrow says whether the documentation lets the waiting job borrow when exactly these jobs are ended.
// The whole set may leave the job inside its quota while a smaller one serves it by borrowing, and then a victim could have stayed.
func (c *Cluster) mayBorrow(victims Set) bool {
	for i, j := range c.Running {
		if victims.Has(i) && j.Queue != c.Owner.Queue && !c.borrowAllows(j) {
			return false
		}
	}
	return !c.searchesInsideQuotaFirst()
}

// searchesInsideQuotaFirst says whether the documented search starts without borrowing.
// It does when borrowWithinCohort is off, another queue has a candidate and the waiting job's queue is below its nominal quota.
// A set found there is minimized without borrowing too, so a smaller set that borrows makes it costlier and breaks no rule.
// Being below nominal in one requested resource is enough here, because the documentation does not say in which.
func (c *Cluster) searchesInsideQuotaFirst() bool {
	if c.BorrowWithin == LowerPriority {
		return false
	}
	usage, _ := c.used(0)
	need, q := c.requested(), c.Owner.Queue
	below := false
	for r := range need {
		below = below || need[r] && usage[q][r] < c.Queues[q].Nominal[r]
	}
	return below && slices.ContainsFunc(c.Running, func(j Job) bool {
		return j.Queue != q && c.policyAllows(j) && c.overNominal(usage, j, need)
	})
}

// cheaper says whether a ends no more jobs, no more of any resource and no higher priority than b, and less of one.
// Kueue promises lower priorities first, so a smaller set of higher priority is not called cheaper.
func (c *Cluster) cheaper(a, b Set) bool {
	ca, cb := c.cost(a), c.cost(b)
	less := false
	for i := range ca {
		if ca[i] > cb[i] {
			return false
		}
		less = less || ca[i] < cb[i]
	}
	return less
}

func (c *Cluster) cost(s Set) [4]int {
	var sum Vec
	top, first := 0, true
	for i, j := range c.Running {
		if s.Has(i) {
			sum = sum.add(j.Total())
			if first || j.Priority > top {
				top, first = j.Priority, false
			}
		}
	}
	return [4]int{s.Len(), sum[gpu], sum[cpu], top}
}
