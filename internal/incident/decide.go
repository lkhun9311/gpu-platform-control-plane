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
// Package incident explains one failed request from what outlives the Pods that handled it.
//
// Design of record: docs/superpowers/specs/2026-12-27-incident-reconstruction-design.md.
package incident

import (
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
)

// State is what a source had to say.
type State string

const (
	// Answered is a source that holds something about the request.
	Answered State = "answered"
	// Empty is a source that answered and holds nothing, which is not evidence that nothing happened.
	Empty State = "empty"
	// Missing is a source that could not be asked or did not answer.
	Missing State = "missing"
)

// Source is one source's state and why it is not Answered.
type Source struct {
	State  State  `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// Row is the usage ledger's record of one handling, as the control API sends it.
type Row struct {
	EntryID      string    `json:"entryId"`
	Source       string    `json:"source"`
	Tenant       string    `json:"tenant"`
	Status       int       `json:"status"`
	Outcome      string    `json:"outcome"`
	CutShort     string    `json:"cutShort"`
	Accuracy     string    `json:"accuracy"`
	InputTokens  int64     `json:"inputTokens"`
	OutputTokens int64     `json:"outputTokens"`
	StartedAt    time.Time `json:"startedAt"`
	EndedAt      time.Time `json:"endedAt"`
	TraceID      string    `json:"traceId"`
}

// Invoice is the invoice whose window a handling ended in.
type Invoice struct {
	WindowFrom string `json:"windowFrom"`
	WindowTo   string `json:"windowTo"`
	Status     string `json:"status"`
	Final      bool   `json:"final"`
}

// Line is the invoice line of one handling.
type Line struct {
	Outcome        string `json:"outcome"`
	InputTokens    int64  `json:"inputTokens"`
	OutputTokens   int64  `json:"outputTokens"`
	AmountUSDExact string `json:"amountUsdExact"`
}

// Finish is the gateway's last line of one handling.
type Finish struct {
	Status    int
	Forwarded bool
	CutShort  string
	Reason    string
}

// Handling is one time the gateway handled a request, named by the entry ID the gateway minted for it.
// A request ID names nothing: any caller may send any, so several handlings and several tenants can share one.
type Handling struct {
	EntryID string
	// Tenant is the one the gateway authenticated, and empty when no source that may say so names one.
	Tenant string
	// Disputed says that the gateway's lines and the ledger name different tenants for this entry ID.
	Disputed bool
	// Unsure says that the ledger's row may belong to another request ID than the one asked for.
	Unsure bool
	// Finish is nil when no finish line is stored.
	Finish *Finish
	Row    *Row
	// Billing is whether billing answered for this handling.
	Billing Source
	Invoice *Invoice
	Line    *Line
}

// Evidence is everything Decide judges from.
type Evidence struct {
	Logs, Usage Source
	Handlings   []Handling
	// LeftOut names what a source held and did not send, or never stored, so there can be handlings that are not listed.
	LeftOut []string
	// Vouched names the ledger's sources that said how far they were read and where they have gaps.
	Vouched []string
	// Gaps are the spans over the request that the ledger cannot vouch for.
	Gaps []string
}

// Verdict says whether a request was charged.
type Verdict string

const (
	Charged    Verdict = "charged"
	NotCharged Verdict = "not charged"
	Unknown    Verdict = "unknown"
	// NoVerdict is the answer for a request ID that several tenants used, because no one answer is true of them all.
	NoVerdict Verdict = "no verdict"
)

// Judged is a verdict and what it rests on.
type Judged struct {
	Verdict Verdict `json:"verdict"`
	Why     string  `json:"why"`
}

// Decide says whether the request was charged, for each handling and as a whole.
//
// It is the only place that makes the verdict.
// "Not charged" needs every source that could contradict it to have answered, so taking any one away gives Unknown.
// So does a ledger with a gap over the request, a source of it that does not say whether it has one, anything a source
// left out, and a handling with no authenticated tenant.
func Decide(ev Evidence) (Judged, []Judged) {
	each := make([]Judged, len(ev.Handlings))
	charged, clear := 0, 0
	unseen := ""
	switch {
	case ev.Logs.State != Answered:
		// A handling whose gateway was killed leaves a log line and no row, so only the logs can show there was no other.
		unseen = "without the gateway's lines another one could go unseen"
	case len(ev.LeftOut) > 0:
		unseen = "not everything was seen: " + strings.Join(ev.LeftOut, "; ")
	}
	for i, h := range ev.Handlings {
		each[i] = decideOne(ev, h)
		switch each[i].Verdict {
		case Charged:
			charged++
		case NotCharged:
			clear++
			// What was not seen could name another tenant for this handling too, so its own verdict says no more than the whole.
			if unseen != "" {
				each[i] = Judged{Unknown, "a final invoice has it at zero, but " + unseen}
			}
		}
	}
	n := len(ev.Handlings)
	names := tenants(ev.Handlings)
	switch {
	case len(names) > 1:
		return Judged{NoVerdict, fmt.Sprintf("this request ID is on handlings of %d tenants, %q; ask again with -tenant or -entry-id", len(names), names)}, each
	case charged > 0:
		return Judged{Charged, fmt.Sprintf("%d of the %d known handlings are on a final invoice of tenant %q with an amount", charged, n, names[0])}, each
	case n == 0:
		return Judged{Unknown, "no source that answered holds a handling of this request, which does not show that there was none"}, each
	case clear < n:
		return Judged{Unknown, fmt.Sprintf("%d of the %d known handlings are not settled", n-clear, n)}, each
	case unseen != "":
		return Judged{Unknown, "every listed handling is free, but " + unseen}, each
	default:
		return Judged{NotCharged, fmt.Sprintf("every handling asked for is of tenant %q and settled at zero", names[0])}, each
	}
}

// tenants is every authenticated tenant of the handlings, each once and in order.
func tenants(hs []Handling) []string {
	var out []string
	for _, h := range hs {
		if h.Tenant != "" && !slices.Contains(out, h.Tenant) {
			out = append(out, h.Tenant)
		}
	}
	slices.Sort(out)
	return out
}

func decideOne(ev Evidence, h Handling) Judged {
	switch {
	case h.Disputed:
		return Judged{Unknown, "the gateway's lines and the usage ledger name different tenants for it"}
	case h.Unsure:
		return Judged{Unknown, "the ledger may hold it for another request ID, and no line of the gateway says that it is this one"}
	case h.Tenant == "":
		// A handling that names nobody says nothing about anybody's charge.
		return Judged{Unknown, "no tenant was authenticated for it, so it is evidence of nobody's charge"}
	case h.Line != nil:
		return decideLine(ev, h)
	case ev.Usage.State == Missing:
		return Judged{Unknown, "the usage ledger did not answer: " + ev.Usage.Reason}
	case h.Row == nil:
		return Judged{Unknown, "the gateway logged this handling and the usage ledger holds no row for it"}
	case h.Billing.State == Missing:
		return Judged{Unknown, "billing did not answer: " + h.Billing.Reason}
	case h.Invoice == nil:
		return Judged{Unknown, "the usage row is recorded and no invoice covers its end yet"}
	case h.Invoice.Final:
		return Judged{Unknown, "the ledger holds a row that the final invoice over its end does not have"}
	default:
		return Judged{Unknown, "the invoice over its end is " + strconv.Quote(h.Invoice.Status) + " and has no line for it yet"}
	}
}

func decideLine(ev Evidence, h Handling) Judged {
	amount, ok := new(big.Rat).SetString(h.Line.AmountUSDExact)
	switch {
	case !ok || amount.Sign() < 0:
		return Judged{Unknown, "the invoice line's amount could not be read"}
	case h.Invoice == nil || !h.Invoice.Final:
		return Judged{Unknown, "it has an invoice line of " + h.Line.AmountUSDExact + " USD, and that invoice is not final"}
	case amount.Sign() > 0:
		return Judged{Charged, "a final invoice has it at " + h.Line.AmountUSDExact + " USD"}
	case ev.Usage.State == Missing:
		return Judged{Unknown, "its final invoice line is zero, and the usage ledger did not answer to confirm it: " + ev.Usage.Reason}
	case h.Row == nil:
		return Judged{Unknown, "its final invoice line is zero, and the usage ledger holds no row for it"}
	case h.Row.InputTokens != h.Line.InputTokens || h.Row.OutputTokens != h.Line.OutputTokens:
		return Judged{Unknown, "its final invoice line is zero, and the ledger counts other tokens than the line"}
	case !slices.Contains(ev.Vouched, h.Row.Source):
		return Judged{Unknown, "its final invoice line is zero, and the ledger does not say whether " + strconv.Quote(h.Row.Source) + ", which it was read from, has gaps"}
	case len(ev.Gaps) > 0:
		return Judged{Unknown, "its final invoice line is zero, and the usage ledger cannot vouch for the time it ran in"}
	default:
		return Judged{NotCharged, "a final invoice has it at zero, and the ledger agrees on the tokens"}
	}
}
