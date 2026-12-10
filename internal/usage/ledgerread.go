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

package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"time"
)

// LedgerRow is one ledger record as the invoice and the reconciliation read it, with the file it came from.
type LedgerRow struct {
	LedgerID string
	ExportedRecord
	// Ended is EndedAt parsed, so the period filter compares instants rather than strings.
	Ended time.Time
}

// ReadStore reads every record of the ledger that keep accepts, page by page through the export's own query.
// keep runs before a row is retained, so a caller after one tenant does not hold the whole file in memory.
func ReadStore(ctx context.Context, s *Store, keep func(ExportedRecord) bool) ([]LedgerRow, error) {
	var out []LedgerRow
	after := int64(0)
	for {
		page, err := s.After(ctx, after, MaxExportLimit)
		if err != nil {
			return nil, err
		}
		for _, r := range page.Records {
			if keep != nil && !keep(r) {
				continue
			}
			row, err := newLedgerRow(page.LedgerID, r)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
		if len(page.Records) < MaxExportLimit {
			return out, nil
		}
		after = page.Records[len(page.Records)-1].Seq
	}
}

// ReadExport reads one or more export pages as GET /usage/records answers them, concatenated.
// Unknown fields are refused, because a field renamed on the export side would otherwise decode as zero and bill nothing.
func ReadExport(r io.Reader) ([]LedgerRow, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var out []LedgerRow
	pages := 0
	for {
		var page ExportPage
		err := dec.Decode(&page)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("export page %d: %w", pages+1, err)
		}
		pages++
		if page.LedgerID == "" {
			return nil, fmt.Errorf("export page %d has no ledgerId, so its rows cannot be told from another file's", pages)
		}
		for _, rec := range page.Records {
			row, err := newLedgerRow(page.LedgerID, rec)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
	}
	if pages == 0 {
		return nil, errors.New("the export holds no page")
	}
	return out, nil
}

// newLedgerRow checks a record against the rules the schema's CHECK constraints encode.
// A file the schema wrote cannot break them, but an export can be edited, and a row that breaks one is refused rather
// than summed as though a gateway had reported it.
func newLedgerRow(ledgerID string, r ExportedRecord) (LedgerRow, error) {
	row := LedgerRow{LedgerID: ledgerID, ExportedRecord: r}
	bad := func(why string) (LedgerRow, error) {
		return row, fmt.Errorf("ledger %s entry %q: %s", ledgerID, r.EntryID, why)
	}
	if r.EntryID == "" {
		return bad("no entry id")
	}
	if r.Tenant == "" {
		return bad("no tenant")
	}
	switch r.Outcome {
	case OutcomeCompleted, OutcomeCutShort, OutcomeIncomplete, OutcomeRefused, OutcomeFailed:
	default:
		return bad("outcome " + r.Outcome + " is not one the ledger records")
	}
	engine := false
	switch r.Accuracy {
	case AccuracyEngineFinal, AccuracyEnginePartial:
		engine = true
	case AccuracyEstimated, AccuracyUnknown:
	default:
		return bad("accuracy " + r.Accuracy + " is not one the ledger records")
	}
	if r.InputTokens < 0 || r.OutputTokens < 0 || r.ContentEvents < 0 ||
		r.InputTokens > MaxTokens || r.OutputTokens > MaxTokens || r.ContentEvents > MaxTokens {
		return bad("a count is outside 0 to MaxTokens")
	}
	if !engine && (r.InputTokens != 0 || r.OutputTokens != 0) {
		return bad("tokens on a record whose accuracy is " + r.Accuracy + ", which carries none")
	}
	if r.Accuracy != AccuracyEstimated && r.ContentEvents != 0 {
		return bad("content events on a record that is not estimated")
	}
	if (r.CostUSD == nil) != (r.PriceSource == "") {
		return bad("a cost without a price source, or a price source without a cost")
	}
	if r.CostUSD != nil {
		c := *r.CostUSD
		if c < 0 || math.IsNaN(c) || math.IsInf(c, 0) {
			return bad(fmt.Sprintf("cost %v is not a cost", c))
		}
		if !engine {
			return bad("a cost on a record whose accuracy is " + r.Accuracy + ", which is never priced")
		}
	}
	if r.Outcome == OutcomeRefused && (r.Accuracy != AccuracyUnknown || r.CostUSD != nil) {
		return bad("a refused request that was served tokens or priced")
	}
	started, err := time.Parse(time.RFC3339Nano, r.StartedAt)
	if err != nil {
		return bad("startedAt: " + err.Error())
	}
	ended, err := time.Parse(time.RFC3339Nano, r.EndedAt)
	if err != nil {
		return bad("endedAt: " + err.Error())
	}
	if ended.Before(started) {
		return bad("ended before it started")
	}
	row.Ended = ended.UTC()
	return row, nil
}

// duplicateEntries returns every entry id that appears more than once, in sorted order of first appearance by id.
func duplicateEntries(rows []LedgerRow) map[string]int {
	seen := make(map[string]int, len(rows))
	for _, r := range rows {
		seen[r.EntryID]++
	}
	dups := map[string]int{}
	for id, n := range seen {
		if n > 1 {
			dups[id] = n
		}
	}
	return dups
}
