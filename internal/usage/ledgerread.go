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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// LedgerRow is one ledger record as the invoice and the reconciliation read it, with the file it came from.
type LedgerRow struct {
	LedgerID string
	ExportedRecord
	// Ended is EndedAt parsed, so the period filter compares instants rather than strings.
	Ended time.Time
}

// Ledgers is what was read: every ledger identity seen, and the rows.
// The identities are kept apart from the rows so a ledger that was read and held nothing is still named.
type Ledgers struct {
	IDs  []string
	Rows []LedgerRow
	// PrunedBefore holds, for each ledger file retention has deleted from, the time before which its records may be missing.
	// An export page does not carry the mark, so a ledger read from an export is never in it.
	PrunedBefore map[string]time.Time
	// PruningUnrecorded names the ledger files that do not record pruning at all, whose losses are unknown.
	PruningUnrecorded map[string]bool
}

// notePruned keeps the latest mark seen for a ledger, since the mark only moves forward and a later page knows more.
func (l *Ledgers) notePruned(id string, before time.Time) {
	if l.PrunedBefore == nil {
		l.PrunedBefore = map[string]time.Time{}
	}
	if have, ok := l.PrunedBefore[id]; !ok || before.After(have) {
		l.PrunedBefore[id] = before
	}
}

// Add merges other into l, keeping IDs sorted and distinct.
func (l *Ledgers) Add(other Ledgers) {
	seen := map[string]bool{}
	for _, id := range append(l.IDs, other.IDs...) {
		seen[id] = true
	}
	l.IDs = l.IDs[:0]
	for id := range seen {
		l.IDs = append(l.IDs, id)
	}
	sort.Strings(l.IDs)
	l.Rows = append(l.Rows, other.Rows...)
	for id, before := range other.PrunedBefore {
		l.notePruned(id, before)
	}
	for id := range other.PruningUnrecorded {
		l.noteUnrecorded(id)
	}
}

func (l *Ledgers) noteUnrecorded(id string) {
	if l.PruningUnrecorded == nil {
		l.PruningUnrecorded = map[string]bool{}
	}
	l.PruningUnrecorded[id] = true
}

// ReadStore reads every record of the ledger that keep accepts, page by page through the export's own query.
// keep runs before a row is retained, so a caller after one tenant does not hold the whole file in memory.
func ReadStore(ctx context.Context, s *Store, keep func(ExportedRecord) bool) (Ledgers, error) {
	out := Ledgers{IDs: []string{s.ID()}}
	after := int64(0)
	for {
		page, err := s.page(ctx, after, MaxExportLimit, false)
		if err != nil {
			return Ledgers{}, err
		}
		for _, r := range page.Records {
			if keep != nil && !keep(r) {
				continue
			}
			row, err := newLedgerRow(page.LedgerID, r)
			if err != nil {
				return Ledgers{}, err
			}
			out.Rows = append(out.Rows, row)
		}
		if len(page.Records) < MaxExportLimit {
			// Read after the last page, so the mark is at least as new as every row kept: it only moves forward.
			p, err := s.Pruning(ctx)
			if err != nil {
				return Ledgers{}, err
			}
			switch {
			case !p.Recorded:
				out.noteUnrecorded(s.ID())
			case p.Pruned:
				out.notePruned(s.ID(), p.Before)
			}
			return out, nil
		}
		after = page.Records[len(page.Records)-1].Seq
	}
}

// recordFields are the JSON names of every export record field, all of which a page must carry.
var recordFields = jsonFieldNames(reflect.TypeFor[ExportedRecord]())

// requiredRecordFields are the record fields a page must carry.
// The trace id is left out of a record that has none, so its absence is a request without a trace, not a cut page.
// So is the cached input count of a request whose engine did not report it.
var requiredRecordFields = slices.DeleteFunc(slices.Clone(recordFields), func(n string) bool {
	return n == "traceId" || n == "cachedInputTokens"
})

// nullableRecordFields may be null: a null cost is an unpriced record, which the export writes as null.
var nullableRecordFields = map[string]bool{"costUSD": true}

func jsonFieldNames(t reflect.Type) []string {
	var out []string
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name != "" && name != "-" {
			out = append(out, name)
		}
	}
	return out
}

// ReadExport reads one or more export pages as GET /usage/records answers them, concatenated.
//
// Every field the export writes must be present, and only a cost may be null.
// Decoding alone would read a missing or null count as zero, so a page cut short by a proxy or written by an older
// gateway would bill nothing for the tokens it lost, and a page with no records field would read as an empty ledger.
// Unknown fields are refused too, because a renamed field is a missing one under another name.
func ReadExport(r io.Reader) (Ledgers, error) {
	dec := json.NewDecoder(r)
	var out Ledgers
	ids := map[string]bool{}
	pages := 0
	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Ledgers{}, fmt.Errorf("export page %d: %w", pages+1, err)
		}
		pages++
		page, err := decodePage(raw)
		if err != nil {
			return Ledgers{}, fmt.Errorf("export page %d: %w", pages, err)
		}
		ids[page.LedgerID] = true
		for _, rec := range page.Records {
			if rec.Seq > page.MaxSeq {
				return Ledgers{}, fmt.Errorf("export page %d: entry %q has seq %d above the page's maxSeq %d",
					pages, rec.EntryID, rec.Seq, page.MaxSeq)
			}
			row, err := checkRow(page.LedgerID, rec, true)
			if err != nil {
				return Ledgers{}, err
			}
			out.Rows = append(out.Rows, row)
		}
	}
	if pages == 0 {
		return Ledgers{}, errors.New("the export holds no page")
	}
	for id := range ids {
		out.IDs = append(out.IDs, id)
	}
	sort.Strings(out.IDs)
	return out, nil
}

// pageFields are the JSON names of an export page's fields.
var pageFields = jsonFieldNames(reflect.TypeFor[ExportPage]())

// requiredPageFields are the page fields that must be present.
// The watermark is absent whenever the recorder cannot vouch for one, and an invoice read from the export does not use
// it, so its absence is not a cut page.
// Losses and the creation time are absent from a gateway older than the loss rows, and an invoice read from the export does not use them
// either: they qualify the watermark, which only the control API's completeness mark reads.
var requiredPageFields = slices.DeleteFunc(slices.Clone(pageFields), func(n string) bool {
	return n == "watermark" || n == "losses" || n == "createdAt"
})

// decodePage decodes one page after checking that every field is present.
func decodePage(raw json.RawMessage) (ExportPage, error) {
	var page ExportPage
	fields, err := members(raw, pageFields)
	if err != nil {
		return page, err
	}
	if err := requireFields(fields, requiredPageFields, nil); err != nil {
		return page, err
	}
	var recs []json.RawMessage
	if err := json.Unmarshal(fields["records"], &recs); err != nil {
		return page, fmt.Errorf("records: %w", err)
	}
	for i, rec := range recs {
		rf, err := members(rec, recordFields)
		if err != nil {
			return page, fmt.Errorf("record %d: %w", i, err)
		}
		if err := requireFields(rf, requiredRecordFields, nullableRecordFields); err != nil {
			return page, fmt.Errorf("record %d: %w", i, err)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&page); err != nil {
		return page, err
	}
	if page.LedgerID == "" {
		return page, errors.New("an empty ledgerId, so its rows cannot be told from another file's")
	}
	return page, nil
}

// members returns the members of a JSON object, refusing a name that is not one of names exactly, or one given twice.
// The struct decode that follows matches names without regard to case and keeps the last of two, so a "Records": []
// after a checked "records" would empty the page, and only names checked here may reach it.
func members(raw json.RawMessage, names []string) (map[string]json.RawMessage, error) {
	allowed := make(map[string]bool, len(names))
	for _, n := range names {
		allowed[n] = true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, _ := tok.(string)
		if !allowed[name] {
			return nil, fmt.Errorf("field %q is not one the export writes", name)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("field %s appears twice", name)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out[name] = v
	}
	return out, nil
}

func requireFields(fields map[string]json.RawMessage, names []string, nullable map[string]bool) error {
	for _, name := range names {
		v, ok := fields[name]
		if !ok {
			return fmt.Errorf("field %s is missing", name)
		}
		if !nullable[name] && string(bytes.TrimSpace(v)) == "null" {
			return fmt.Errorf("field %s is null", name)
		}
	}
	return nil
}

// The range of times the ledger can hold as Unix nanoseconds, exclusive of 0, which the schema refuses.
var (
	minLedgerTime = time.Unix(0, 1)
	maxLedgerTime = time.Unix(0, math.MaxInt64)
)

// newLedgerRow checks a record read from the ledger file itself against every rule the schema's CHECK constraints
// encode.
// A file the schema wrote cannot break them, but an export can be edited, and a row that breaks one is refused rather
// than summed as though a gateway had reported it.
func newLedgerRow(ledgerID string, r ExportedRecord) (LedgerRow, error) {
	return checkRow(ledgerID, r, false)
}

// checkRow is newLedgerRow for a record read from the file, or from an export when exported is set.
func checkRow(ledgerID string, r ExportedRecord, exported bool) (LedgerRow, error) {
	row := LedgerRow{LedgerID: ledgerID, ExportedRecord: r}
	why := identityProblem(r, exported)
	if why == "" {
		why = meteringProblem(r)
	}
	var ended time.Time
	if why == "" {
		ended, why = timeProblem(r)
	}
	if why != "" {
		return row, fmt.Errorf("ledger %s entry %q: %s", ledgerID, r.EntryID, why)
	}
	row.Ended = ended.UTC()
	return row, nil
}

// identityProblem checks the fields that say which request a record is, and returns why it is refused, or "".
func identityProblem(r ExportedRecord, exported bool) string {
	// A seq is a rowid, which SQLite numbers from 1, and the reconciliation selects rows by it.
	if r.Seq <= 0 {
		return fmt.Sprintf("seq %d is not a row number", r.Seq)
	}
	if r.EntryID == "" {
		return "no entry id"
	}
	// The schema counts the tenant in characters, as SQLite's length() does, which stops at the first NUL.
	if n := sqliteTextLength(r.Tenant); n < 1 || n > MaxIDBytes {
		return fmt.Sprintf("a tenant of %d characters as SQLite counts them, outside 1 to %d", n, MaxIDBytes)
	}
	// The schema counts the request id and model in stored bytes.
	// Only an exported request id may have been widened: the gateway stores its bytes as they came, while the model
	// was decoded from the request's JSON before it was cut, so it was stored as valid UTF-8 and exports unchanged.
	ridBytes := len(r.RequestID)
	if exported {
		ridBytes = storedBytesAtLeast(r.RequestID)
	}
	if ridBytes > MaxIDBytes || len(r.Model) > MaxIDBytes {
		return fmt.Sprintf("a request id or model that cannot have been %d bytes or fewer when stored", MaxIDBytes)
	}
	if r.Status < 100 || r.Status > 599 {
		return fmt.Sprintf("status %d is not an HTTP status", r.Status)
	}
	return ""
}

// meteringProblem checks what a record says was served and what it cost, and returns why it is refused, or "".
func meteringProblem(r ExportedRecord) string {
	switch r.Outcome {
	case OutcomeCompleted, OutcomeCutShort, OutcomeIncomplete, OutcomeRefused, OutcomeFailed:
	default:
		return "outcome " + r.Outcome + " is not one the ledger records"
	}
	if (r.Outcome == OutcomeCutShort) != (r.CutShort != "") {
		return "a cut_short outcome without a cause, or a cause on another outcome"
	}
	engine := false
	switch r.Accuracy {
	case AccuracyEngineFinal, AccuracyEnginePartial:
		engine = true
	case AccuracyEstimated, AccuracyUnknown:
	default:
		return "accuracy " + r.Accuracy + " is not one the ledger records"
	}
	if r.InputTokens < 0 || r.OutputTokens < 0 || r.ContentEvents < 0 ||
		r.InputTokens > MaxTokens || r.OutputTokens > MaxTokens || r.ContentEvents > MaxTokens {
		return "a count is outside 0 to MaxTokens"
	}
	if !engine && (r.InputTokens != 0 || r.OutputTokens != 0) {
		return "tokens on a record whose accuracy is " + r.Accuracy + ", which carries none"
	}
	if c := r.CachedInputTokens; c != nil && (!engine || *c < 0 || *c > r.InputTokens) {
		return "a cached input count that is not a part of its input tokens"
	}
	if r.Accuracy != AccuracyEstimated && r.ContentEvents != 0 {
		return "content events on a record that is not estimated"
	}
	if (r.CostUSD == nil) != (r.PriceSource == "") {
		return "a cost without a price source, or a price source without a cost"
	}
	if r.CostUSD != nil {
		c := *r.CostUSD
		if c < 0 || math.IsNaN(c) || math.IsInf(c, 0) {
			return fmt.Sprintf("cost %v is not a cost", c)
		}
		if !engine {
			return "a cost on a record whose accuracy is " + r.Accuracy + ", which is never priced"
		}
	}
	if r.Outcome == OutcomeRefused && (r.Accuracy != AccuracyUnknown || r.CostUSD != nil) {
		return "a refused request that was served tokens or priced"
	}
	return ""
}

// sqliteTextLength is SQLite's length() of a TEXT value: its characters up to the first NUL.
func sqliteTextLength(s string) int {
	if i := strings.IndexByte(s, 0); i >= 0 {
		s = s[:i]
	}
	return utf8.RuneCountInString(s)
}

// storedBytesAtLeast is the fewest bytes s can have had in the ledger.
// The gateway stores a request id's bytes as they came, which need not be UTF-8, and the export's JSON encoder turns
// each invalid byte into U+FFFD, three bytes.
// So each U+FFFD in an exported request id may stand for one stored byte, and only an id too long even then was too
// long for the schema.
func storedBytesAtLeast(s string) int {
	return len(s) - 2*strings.Count(s, string(utf8.RuneError))
}

// timeProblem parses the record's times and returns its end, or why they are refused.
func timeProblem(r ExportedRecord) (time.Time, string) {
	started, err := time.Parse(time.RFC3339Nano, r.StartedAt)
	if err != nil {
		return time.Time{}, "startedAt: " + err.Error()
	}
	ended, err := time.Parse(time.RFC3339Nano, r.EndedAt)
	if err != nil {
		return time.Time{}, "endedAt: " + err.Error()
	}
	if started.Before(minLedgerTime) || ended.After(maxLedgerTime) {
		return time.Time{}, "a time outside what the ledger's Unix nanoseconds can hold"
	}
	if ended.Before(started) {
		return time.Time{}, "ended before it started"
	}
	return ended, ""
}

// duplicateEntries returns every entry id that appears more than once, with how often.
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
