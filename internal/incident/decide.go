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

// Handling is one time the gateway handled the request; a retry with the same request ID is another.
type Handling struct {
	EntryID string
	Tenant  string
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
	// Truncated says that a source held more than it sent, so there can be handlings that are not listed.
	Truncated bool
}

// Verdict says whether a request was charged.
type Verdict string

const (
	Charged    Verdict = "charged"
	NotCharged Verdict = "not charged"
	Unknown    Verdict = "unknown"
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
func Decide(ev Evidence) (Judged, []Judged) {
	each := make([]Judged, len(ev.Handlings))
	charged, clear := 0, 0
	for i, h := range ev.Handlings {
		each[i] = decideOne(ev.Usage, h)
		switch each[i].Verdict {
		case Charged:
			charged++
		case NotCharged:
			clear++
		}
	}
	n := len(ev.Handlings)
	switch {
	case charged > 0:
		return Judged{Charged, fmt.Sprintf("%d of the %d known handlings are on a final invoice with an amount", charged, n)}, each
	case n == 0:
		return Judged{Unknown, "no source that answered holds a handling of this request, which does not show that there was none"}, each
	case clear < n:
		return Judged{Unknown, fmt.Sprintf("%d of the %d known handlings are not settled", n-clear, n)}, each
	case ev.Logs.State != Answered:
		// A handling whose gateway was killed leaves a log line and no row, so only the logs can show there was no other.
		return Judged{Unknown, "every known handling is free, but without the gateway's lines another one could go unseen"}, each
	case ev.Truncated:
		return Judged{Unknown, "every listed handling is free, but a source held more than it sent"}, each
	default:
		return Judged{NotCharged, "every handling is settled at zero"}, each
	}
}

func decideOne(usage Source, h Handling) Judged {
	if h.Line != nil {
		return decideLine(usage, h)
	}
	switch {
	case usage.State == Missing:
		return Judged{Unknown, "the usage ledger did not answer: " + usage.Reason}
	case h.Row == nil && h.Finish != nil && h.Tenant == "" && !h.Finish.Forwarded:
		// The ledger's rows are per tenant, so this is the one handling that has no row by design.
		return Judged{NotCharged, "the gateway refused it before it knew a tenant and asked no backend, and the ledger holds no row"}
	case h.Row == nil:
		return Judged{Unknown, "the gateway logged this handling and the usage ledger holds no row for it"}
	case h.Billing.State == Missing:
		return Judged{Unknown, "billing did not answer: " + h.Billing.Reason}
	case h.Invoice == nil:
		return Judged{Unknown, "the usage row is recorded and no invoice covers its end yet"}
	case h.Invoice.Final:
		return Judged{Unknown, "the ledger holds a row that the final invoice over its end does not have"}
	default:
		return Judged{Unknown, "the invoice over its end is " + h.Invoice.Status + " and has no line for it yet"}
	}
}

func decideLine(usage Source, h Handling) Judged {
	amount, ok := new(big.Rat).SetString(h.Line.AmountUSDExact)
	switch {
	case !ok || amount.Sign() < 0:
		return Judged{Unknown, "the invoice line's amount could not be read"}
	case h.Invoice == nil || !h.Invoice.Final:
		return Judged{Unknown, "it has an invoice line of " + h.Line.AmountUSDExact + " USD, and that invoice is not final"}
	case amount.Sign() > 0:
		return Judged{Charged, "a final invoice has it at " + h.Line.AmountUSDExact + " USD"}
	case usage.State == Missing:
		return Judged{Unknown, "its final invoice line is zero, and the usage ledger did not answer to confirm it: " + usage.Reason}
	case h.Row == nil:
		return Judged{Unknown, "its final invoice line is zero, and the usage ledger holds no row for it"}
	case h.Row.InputTokens != h.Line.InputTokens || h.Row.OutputTokens != h.Line.OutputTokens:
		return Judged{Unknown, "its final invoice line is zero, and the ledger counts other tokens than the line"}
	default:
		return Judged{NotCharged, "a final invoice has it at zero, and the ledger agrees on the tokens"}
	}
}
