/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package sloledger

import (
	"sort"
	"time"
)

// Verdict is what one objective says about one request.
type Verdict uint8

const (
	// Good and Bad are counted, and their sum is the objective's denominator.
	Good Verdict = iota
	Bad
	// Excluded is known to be outside the objective: a refusal, a caller's mistake, a client that left by itself.
	Excluded
	// Unknown is a request whose records do not settle it; it could be any of the three above.
	Unknown
)

func (v Verdict) String() string { return [...]string{"good", "bad", "excluded", "unknown"}[v] }

// The objectives, in the order of every array indexed by objective.
const (
	Completion = iota
	FirstContent
	Gap
	GoodRequest
	numObjectives
)

// Objective is one bar and its target; the numbers are a lab profile, fixed in the design before any run used them.
type Objective struct {
	Name string
	// TargetPermille is the share of counted requests that must be good, in thousandths, so the comparison is in integers.
	TargetPermille int
}

// Objectives are the four objectives.
// The good request's target is 100% less the three budgets added.
// That is a choice and no guarantee: the objectives count different requests, so the three can be met and the fourth missed.
var Objectives = [numObjectives]Objective{
	{"completion", 990},
	{"first_content", 950},
	{"gap", 990},
	{"good_request", 930},
}

const (
	// firstContentBar is the 1.5 s the first-content histogram has an edge at, and the gateway's own streamFirstContentObjective.
	firstContentBar = 1500 * time.Millisecond
	// gapBar is the largest edge of the gateway's gap histogram.
	gapBar = 5 * time.Second
)

// The reasons a request got its verdicts, counted in the report so that no rule works unseen.
const (
	WhyAgreed          = "client and gateway agree"
	WhyClientOnly      = "client row only"
	WhyGatewayOnly     = "gateway record only"
	WhyGatewayDecided  = "client could not tell, gateway decided"
	WhyDisagree        = "client and gateway disagree"
	WhyNoAnswer        = "client had no answer"
	WhyInFlight        = "arrived at a gateway that wrote no end"
	WhyUnpaired        = "gateway handling that no client row can be paired with"
	WhyClientUndecided = "client could not tell and no gateway end"
	WhySeveral         = "several handlings under one id"
	WhyClientConflict  = "client rows contradict each other"
	WhyOpaque          = "answer the gateway could not follow"
	WhyOldRecord       = "record without the stream fields"
	WhyBrokenRecord    = "record that contradicts itself"
	WhyMissingRow      = "client row the file no longer holds"
)

// Request is one request and what each objective says about it.
type Request struct {
	ID  string
	V   [numObjectives]Verdict
	Why string
}

// Counts are one objective's four counts.
type Counts struct{ Good, Bad, Excluded, Unknown int }

// Result is the ledger of one record set.
type Result struct {
	Requests []Request
	Counts   [numObjectives]Counts
	// Why counts the requests by the reason of their verdicts.
	Why map[string]int
	// Outside counts what the records hold that is no streaming request: rows never sent, and requests that asked for no stream.
	Outside map[string]int
	// Missing lists why the record set cannot bound the answer at all; any entry makes every verdict NO RESULT.
	Missing []string
	// Models are the model labels the gateway counted under, for the reader of the budget state.
	Models []string
}

// gatewayOutcomeClass is the completion verdict of each outcome of gpuaas_gateway_stream_outcomes_total.
// It is held equal to the rule file's sets by a test.
var gatewayOutcomeClass = map[string]Verdict{
	"complete":          Good,
	"cut_after_content": Bad, "cut_before_content": Bad, "engine_error": Bad, "failed": Bad,
	"refused": Excluded, "caller_error": Excluded, "client_left": Excluded, "client_left_late": Excluded,
	"unknown": Unknown,
}

const (
	outcomeClientLeftLate = "client_left_late"
	// outcomeNone is what the gateway writes for a request it counted under no stream outcome.
	outcomeNone = "none"
)

// contradictsItself reports a done line that no gateway writes: a time that runs backwards, or an answer complete under a status that is not 2xx.
// Such a line was damaged or made up, so none of its fields is believed.
func contradictsItself(d *GatewayLine, class Verdict) bool {
	switch {
	case d.EndedUnixNanos < d.EnteredUnixNanos, d.FirstContentWaitNanos < 0, d.MaxContentGapNanos < 0:
		return true
	case class == Good && (d.Status < 200 || d.Status > 299):
		return true
	case d.StreamEndedUnixNanos != 0 && (d.StreamEndedUnixNanos < d.EnteredUnixNanos || d.StreamEndedUnixNanos > d.EndedUnixNanos):
		return true
	case d.FirstContentUnixNanos != 0 && (d.FirstContentUnixNanos < d.EnteredUnixNanos || d.FirstContentUnixNanos > d.EndedUnixNanos):
		return true
	case d.LastContentUnixNanos != 0 && (d.LastContentUnixNanos < d.FirstContentUnixNanos || d.LastContentUnixNanos > d.EndedUnixNanos):
		return true
	case d.FirstContentWaitNanos != 0 && d.FirstContentWaitNanos < d.FirstContentUnixNanos-d.EnteredUnixNanos:
		// The wait is counted from the handler's entry, which is before the entered stamp, so it is never the shorter of the two.
		return true
	}
	return false
}

// gatewayVerdicts reads completion, first content and the gap from one done line.
//
// Every interval is between two stamps of the gateway's own clock.
func gatewayVerdicts(d *GatewayLine) (v [3]Verdict, why string) {
	unknown := [3]Verdict{Unknown, Unknown, Unknown}
	class, known := gatewayOutcomeClass[d.StreamOutcome]
	if !known {
		return unknown, WhyOldRecord
	}
	if contradictsItself(d, class) {
		return unknown, WhyBrokenRecord
	}
	if class == Unknown {
		// Compressed, or not an event stream: the gateway could not see its end or its content.
		return unknown, WhyOpaque
	}
	v[Completion] = class
	if d.FirstContentUnixNanos == 0 {
		v[FirstContent], v[Gap] = Excluded, Excluded
		if d.StreamOutcome == outcomeClientLeftLate {
			// It left with nothing after the bar, which no histogram sees.
			v[FirstContent] = Bad
		}
		return v, WhyGatewayOnly
	}
	switch wait := time.Duration(d.FirstContentWaitNanos); {
	case wait == 0, d.FirstContentAtEnd:
		// Not recorded, or content that left only as the handler returned, which the record timed before the histogram did.
		v[FirstContent] = Unknown
	case wait <= firstContentBar:
		v[FirstContent] = Good
	default:
		v[FirstContent] = Bad
	}
	if d.LastContentUnixNanos == 0 || d.StreamEndedUnixNanos == 0 {
		v[Gap] = Unknown
		return v, WhyGatewayOnly
	}
	// The wait after the last content counts too: a stream that stalls and is then cut has no later content to close the gap.
	// A stream end stamped a moment before the last flush returned is a wait of nothing; the last content is still before the handler's return.
	longest := max(time.Duration(d.MaxContentGapNanos), time.Duration(d.StreamEndedUnixNanos-d.LastContentUnixNanos))
	v[Gap] = Good
	if longest > gapBar {
		v[Gap] = Bad
	}
	return v, WhyGatewayOnly
}

// clientView is what a client row can say about completion.
type clientView struct {
	completion Verdict
	// undecided says the client's word is not the gateway's definition, so only a gateway end can decide.
	undecided bool
	// noAnswer says nothing came back, so the client cannot tell a dead gateway from a broken path.
	noAnswer bool
	// refusedStatus says a status other than 200 came back, so there was no stream to time.
	refusedStatus bool
}

func viewOf(r *ClientRow) clientView {
	switch r.Outcome {
	case clientCompleted:
		// A probe row is completed without having read the stream, so only a row that saw [DONE] is a complete answer.
		if r.Done && r.Status == 200 {
			return clientView{completion: Good}
		}
		return clientView{undecided: true}
	case clientStreamCut:
		// With [DONE] the client still calls a stream cut when it held no content frame, which the gateway calls complete.
		if r.Done {
			return clientView{undecided: true}
		}
		return clientView{completion: Bad}
	case client5xx:
		return clientView{completion: Bad, refusedStatus: true}
	case clientLimited:
		return clientView{completion: Excluded, refusedStatus: true}
	case clientHTTPOther:
		// A 404 is the caller's mistake from the gateway and a loss from an engine, and the client cannot tell which.
		return clientView{undecided: true, refusedStatus: true}
	case clientTimeout, clientCancelled:
		return clientView{completion: Excluded}
	}
	return clientView{noAnswer: true}
}

// handling is one time the gateway handled a request: a done line, or an arrive line with no end.
type handling struct {
	done *GatewayLine
	old  bool
}

// join gives one request its three verdicts from a client row and the gateway's handlings under its id.
//
// Nothing here compares a time of the client with a time of the gateway, so no skew between their clocks can change a verdict.
func join(c *ClientRow, hs []handling) ([3]Verdict, string) {
	unknown := [3]Verdict{Unknown, Unknown, Unknown}
	view := viewOf(c)
	switch {
	case view.noAnswer:
		return unknown, WhyNoAnswer
	case len(hs) > 1:
		return unknown, WhySeveral
	}
	g, why := unknown, ""
	if len(hs) == 1 && hs[0].done != nil {
		g, why = gatewayVerdicts(hs[0].done)
	}
	// A done line that says nothing is a missing gateway end like any other, so it must not silence a client that saw the loss.
	if why != WhyGatewayOnly {
		switch {
		case !view.undecided:
			v := [3]Verdict{view.completion, Unknown, Unknown}
			if view.refusedStatus {
				v[FirstContent], v[Gap] = Excluded, Excluded
			}
			return v, WhyClientOnly
		case why != "":
			return unknown, why
		}
		return unknown, WhyClientUndecided
	}
	switch {
	case view.undecided:
		return g, WhyGatewayDecided
	case g[Completion] != view.completion:
		// Neither record is preferred: the client may have lost an answer the gateway delivered, or timed one differently.
		return unknown, WhyDisagree
	}
	return g, WhyAgreed
}

// joint is the good request's verdict: the first of bad, unknown, excluded and good that applies.
func joint(v [3]Verdict) Verdict {
	switch {
	case v[Completion] == Bad || v[FirstContent] == Bad || v[Gap] == Bad:
		return Bad
	case v[Completion] == Unknown || v[FirstContent] == Unknown || v[Gap] == Unknown:
		return Unknown
	case v[Completion] == Excluded:
		return Excluded
	}
	return Good
}

type slot struct{ step, seq int }

// add puts one request in the ledger under each objective.
func (res *Result) add(id string, v [3]Verdict, why string) {
	q := Request{ID: id, Why: why}
	copy(q.V[:], v[:])
	q.V[GoodRequest] = joint(v)
	res.Requests = append(res.Requests, q)
	res.Why[why]++
	for o, verdict := range q.V {
		switch verdict {
		case Good:
			res.Counts[o].Good++
		case Bad:
			res.Counts[o].Bad++
		case Excluded:
			res.Counts[o].Excluded++
		default:
			res.Counts[o].Unknown++
		}
	}
}

var allUnknown = [3]Verdict{Unknown, Unknown, Unknown}

// addClient puts the client's requests in the ledger, each joined with the gateway's handlings under its id.
//
// It returns the ids it used, and demote: whether a gateway handling without a client row may still have one that cannot be found.
// It also returns whether the list is whole: it has rows, and no fewer than its meta counts.
func (res *Result) addClient(client *ClientRecords, byID map[string][]handling) (paired map[string]bool, demote, whole bool) {
	paired = map[string]bool{}
	rows, conflicts := bySlot(client.Rows)
	for range conflicts {
		res.add("", allUnknown, WhyClientConflict)
	}
	// The handling of a slot that has no usable row is left without its witness.
	demote = len(conflicts) > 0
	// Counted over every row, the conflicting ones too: an id that a contradicted slot also names is no longer one request's.
	idSlots := map[string]map[slot]bool{}
	for _, r := range client.Rows {
		if r.Outcome != clientUnsent && r.RequestID != "" {
			if idSlots[r.RequestID] == nil {
				idSlots[r.RequestID] = map[slot]bool{}
			}
			idSlots[r.RequestID][slot{r.Step, r.Seq}] = true
		}
	}
	for i := range rows {
		r := &rows[i]
		switch {
		case r.Outcome == clientUnsent:
			res.Outside["client rows never sent"]++
		case r.RequestID == "":
			demote = true
			v, why := join(r, nil)
			res.add("", v, why)
		case len(idSlots[r.RequestID]) > 1:
			// One id on two requests names neither of them.
			paired[r.RequestID] = true
			res.add(r.RequestID, allUnknown, WhyClientConflict)
		default:
			paired[r.RequestID] = true
			v, why := join(r, byID[r.RequestID])
			res.add(r.RequestID, v, why)
		}
		// The client never retries, so more than one attempt is its transport sending the request again.
		// The gateway may then hold a second handling under another id, which no row can be paired with.
		demote = demote || r.Attempts > 1
	}
	held := len(rows) + len(conflicts)
	switch {
	case client.Written >= 0 && held > client.Written:
		res.Missing = append(res.Missing, "the client file holds more rows than its meta says were written")
	case client.Written >= 0:
		for range client.Written - held {
			res.add("", allUnknown, WhyMissingRow)
		}
		demote = demote || client.Written > held
	case client.Truncated:
		res.Missing = append(res.Missing, "the client file is truncated and no meta file says how many rows it had")
	}
	// A list with no row, or with rows the meta counts and the file does not hold, names fewer requests than were sent.
	whole = len(rows) > 0 && (client.Written < 0 || client.Written == held) && !client.Truncated
	return paired, demote, whole
}

// Score joins the records and counts them.
// Either argument may be nil, and not both.
func Score(gw *GatewayRecords, client *ClientRecords) *Result {
	res := &Result{Why: map[string]int{}, Outside: map[string]int{}}
	byID, order := handlingsByID(gw, res)
	paired, demote, whole := map[string]bool{}, false, false
	if client != nil {
		paired, demote, whole = res.addClient(client, byID)
	}
	gatewayOnly := 0
	for _, id := range order {
		if paired[id] {
			continue
		}
		for _, h := range byID[id] {
			gatewayOnly++
			switch {
			case demote:
				res.add(id, allUnknown, WhyUnpaired)
			case h.old:
				res.add(id, allUnknown, WhyOldRecord)
			case h.done == nil:
				res.add(id, allUnknown, WhyInFlight)
			default:
				v, why := gatewayVerdicts(h.done)
				res.add(id, v, why)
			}
		}
	}
	// With the client's whole list the population is that list, and a torn gateway file only leaves some of it to the client's word.
	// Without it, or with handlings of other callers in the file, nothing says how many requests the missing end held.
	// A list that is not whole cannot say whose requests the lost end held either.
	if gw != nil && gw.Truncated && (!whole || gatewayOnly > 0) {
		res.Missing = append(res.Missing, "a gateway file is truncated and no client list bounds what it lost")
	}
	sort.Strings(res.Models)
	return res
}

// bySlot keeps one row for each schedule slot of the client.
// Two different rows for one slot are returned as a conflict, because the client writes each slot once.
func bySlot(rows []ClientRow) (kept []ClientRow, conflicts []slot) {
	n := map[slot]int{}
	for _, r := range rows {
		n[slot{r.Step, r.Seq}]++
	}
	told := map[slot]bool{}
	for _, r := range rows {
		s := slot{r.Step, r.Seq}
		switch {
		case n[s] == 1:
			kept = append(kept, r)
		case !told[s]:
			told[s] = true
			conflicts = append(conflicts, s)
		}
	}
	return kept, conflicts
}

// handlingsByID groups the gateway's lines into handlings of streaming requests, by request id in first-seen order.
//
// An arrive line and a done line of one id cannot be matched one to one when the id was used twice, so only their numbers are used:
// every done line is a handling that ended, and every arrive line beyond them is one that did not.
func handlingsByID(gw *GatewayRecords, res *Result) (map[string][]handling, []string) {
	byID := map[string][]handling{}
	var order []string
	if gw == nil {
		return byID, order
	}
	type tally struct {
		stream, other, old int
		dones              []*GatewayLine
	}
	tallies := map[string]*tally{}
	of := func(id string) *tally {
		t := tallies[id]
		if t == nil {
			t = &tally{}
			tallies[id] = t
			order = append(order, id)
		}
		return t
	}
	for i := range gw.Arrives {
		a := &gw.Arrives[i]
		switch t := of(a.RequestID); {
		case a.Stream == nil:
			t.old++
		case *a.Stream:
			t.stream++
		default:
			t.other++
		}
	}
	for i := range gw.Dones {
		t := of(gw.Dones[i].RequestID)
		t.dones = append(t.dones, &gw.Dones[i])
	}
	models := map[string]bool{}
	for _, id := range order {
		t := tallies[id]
		// A gateway that writes the stream field on arrival writes the outcome at the end, so each line says which gateway wrote it.
		// The older one's lines are counted by themselves, and take nothing from the handlings a later gateway recorded under the same id.
		ended, silent := 0, 0
		for _, d := range t.dones {
			if d.StreamOutcome == outcomeNone {
				// Refused before the body was read, or a request that asked for no stream.
				res.Outside["gateway requests that asked for no stream"]++
				continue
			}
			if d.StreamOutcome == "" {
				silent++
				continue
			}
			ended++
			byID[id] = append(byID[id], handling{done: d})
			if d.Model != "" && !models[d.Model] {
				models[d.Model] = true
				res.Models = append(res.Models, d.Model)
			}
		}
		// Nothing says whether an older gateway's request asked for a stream, so each is kept as one the objectives may have held.
		for range max(t.old, silent) {
			byID[id] = append(byID[id], handling{old: true})
		}
		// A done line without an outcome and without an old arrival of its own may be the end of a stream that arrived, and is not counted twice.
		for range t.stream - ended - max(0, silent-t.old) {
			byID[id] = append(byID[id], handling{})
		}
	}
	return byID, order
}
