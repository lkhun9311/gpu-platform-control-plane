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
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The export lets a control-path service copy the ledger without the gateway ever calling it.
//
// The gateway keeps writing to its own file whatever happens downstream, and the reader pulls by cursor when it can.
// So a reader that is down delays its copy and never touches a request.

// Export page limits.
const (
	// DefaultExportLimit is the page a request with no limit gets.
	DefaultExportLimit = 500
	// MaxExportLimit bounds one page, so one read cannot hold a connection the writer needs for long.
	MaxExportLimit = 5000
)

// identitySchema is additive and outside the versioned schema, so a version 2 file gains it on open and an older binary
// that opens the file again ignores it.
const identitySchema = `CREATE TABLE IF NOT EXISTS ledger_identity (
	id TEXT NOT NULL PRIMARY KEY CHECK (length(id) > 0)
) STRICT`

// ensureIdentity gives the file a random identity the first time it is opened.
//
// A reader keeps its cursor per identity.
// A new file, as on a pod whose emptyDir was replaced, numbers its rows from 1 again, and without a new identity a
// reader holding a cursor past that point would skip every row up to it.
func (s *Store) ensureIdentity() error {
	if _, err := s.db.Exec(identitySchema); err != nil {
		return fmt.Errorf("usage ledger %s identity table: %w", s.path, err)
	}
	var id string
	err := s.db.QueryRow(`SELECT id FROM ledger_identity LIMIT 1`).Scan(&id)
	if err == nil {
		s.id = id
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read usage ledger %s identity: %w", s.path, err)
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Errorf("mint usage ledger identity: %w", err)
	}
	id = hex.EncodeToString(b)
	if _, err := s.db.Exec(`INSERT INTO ledger_identity (id) VALUES (?)`, id); err != nil {
		return fmt.Errorf("record usage ledger %s identity: %w", s.path, err)
	}
	s.id = id
	return nil
}

// watermarkFloorSchema keeps the highest watermark the export has advertised from this file.
// It is additive and outside the versioned schema, as the identity table is, so an older binary ignores it.
// It lives in the ledger file because a reader's cursor and mark belong to that file: a replaced file starts both again.
const watermarkFloorSchema = `CREATE TABLE IF NOT EXISTS watermark_floor (
	id INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
	unix_nanos INTEGER NOT NULL
) STRICT`

// WatermarkFloor is the highest watermark ever advertised from this file, or the zero time when none was.
// A recorder starts from it, so a process whose clock is behind its predecessor's never stamps a record below a
// watermark a reader already holds.
func (s *Store) WatermarkFloor(ctx context.Context) (time.Time, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT unix_nanos FROM watermark_floor WHERE id = 1`).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("read usage ledger %s watermark floor: %w", s.path, err)
	}
	return time.Unix(0, n).UTC(), nil
}

// raiseWatermarkFloor records w as advertised, keeping the larger of it and what is already there.
func (s *Store) raiseWatermarkFloor(ctx context.Context, w time.Time) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO watermark_floor (id, unix_nanos) VALUES (1, ?)
		ON CONFLICT (id) DO UPDATE SET unix_nanos = max(unix_nanos, excluded.unix_nanos)`, w.UnixNano()); err != nil {
		return fmt.Errorf("record usage ledger %s watermark floor: %w", s.path, err)
	}
	return nil
}

// ID is the ledger file's identity.
func (s *Store) ID() string { return s.id }

// ExportedRecord is one ledger row with its position in the file.
type ExportedRecord struct {
	// Seq is the row's rowid.
	// The recorder is the file's only writer and commits one batch at a time, so a row with a lower Seq is never
	// committed after one with a higher Seq becomes visible, and reading by Seq skips nothing.
	Seq           int64    `json:"seq"`
	EntryID       string   `json:"entryId"`
	RequestID     string   `json:"requestId"`
	Tenant        string   `json:"tenant"`
	Model         string   `json:"model"`
	Status        int      `json:"status"`
	Outcome       string   `json:"outcome"`
	CutShort      string   `json:"cutShort"`
	Accuracy      string   `json:"accuracy"`
	InputTokens   int64    `json:"inputTokens"`
	OutputTokens  int64    `json:"outputTokens"`
	ContentEvents int64    `json:"contentEvents"`
	CostUSD       *float64 `json:"costUSD"`
	PriceSource   string   `json:"priceSource"`
	StartedAt     string   `json:"startedAt"`
	EndedAt       string   `json:"endedAt"`
	// TraceID is left out when empty, so a page of rows without traces reads as it did before version 3.
	TraceID string `json:"traceId,omitempty"`
	// CachedInputTokens is left out when the engine did not report it, so such a row reads as it did before the field.
	CachedInputTokens *int64 `json:"cachedInputTokens,omitempty"`
}

// ExportPage is what the export endpoint answers.
type ExportPage struct {
	LedgerID string `json:"ledgerId"`
	// MaxSeq is the highest Seq in the file when the page was read.
	// Prune never deletes the highest row, so within one LedgerID it never goes down.
	// A reader whose cursor is above it is reading some other file, and must start over.
	MaxSeq  int64            `json:"maxSeq"`
	Records []ExportedRecord `json:"records"`
	// Watermark is a time before which every record the gateway was given is in this file or counted lost, read before
	// the page's snapshot.
	// A reader that reaches the file's end with this page may therefore treat every row that ended before it as read.
	// It is absent when the recorder cannot vouch for one, as after a restart with records of unknown age in the spool.
	Watermark *string `json:"watermark,omitempty"`
	// Losses are the spans of time this file cannot vouch for, read in the page's snapshot; see losses.go.
	Losses []ExportedLoss `json:"losses"`
	// CreatedAt is when the file was first opened: a reader meeting it for the first time cannot vouch for earlier.
	CreatedAt string `json:"createdAt"`
}

// StorableModel returns m in a form every reader of the export can store, within MaxIDBytes.
// A text column of PostgreSQL holds every character but NUL, so only a NUL is replaced, by U+FFFD.
// Every other character stays, because the model name is what a reader looks a price up by.
func StorableModel(m string) string {
	if !strings.Contains(m, "\x00") {
		return m
	}
	m = strings.ReplaceAll(m, "\x00", "\uFFFD")
	if len(m) > MaxIDBytes {
		m = strings.ToValidUTF8(m[:MaxIDBytes], "")
	}
	return m
}

// After returns up to limit records with Seq above after, in Seq order, with the file's losses and creation time.
func (s *Store) After(ctx context.Context, after int64, limit int) (ExportPage, error) {
	return s.page(ctx, after, limit, true)
}

// page reads one export page; withLosses also reads the loss and creation tables in the same snapshot.
// ReadStore passes false: the invoice and reconcile commands read only records, and a ledger written before those tables
// existed is at the same schema version and has none, so requiring them would refuse a file they always could read.
func (s *Store) page(ctx context.Context, after int64, limit int, withLosses bool) (ExportPage, error) {
	page := ExportPage{LedgerID: s.id, Records: []ExportedRecord{}}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, fmt.Errorf("begin usage export: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// MaxSeq and the page come from one snapshot, so a page is never longer than the MaxSeq beside it says.
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(rowid), 0) FROM usage_records`).Scan(&page.MaxSeq); err != nil {
		return page, fmt.Errorf("usage export max seq: %w", err)
	}
	traceID := "trace_id"
	if s.noTraceID {
		traceID = "''"
	}
	cached := "cached_input_tokens"
	if s.noCachedInput {
		cached = "NULL"
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, entry_id, request_id, tenant, model, status, outcome, cut_short,
		accuracy, input_tokens, output_tokens, content_events, cost_usd, price_source,
		started_at_unix_nanos, ended_at_unix_nanos, `+traceID+`, `+cached+`
		FROM usage_records WHERE rowid > ? ORDER BY rowid LIMIT ?`, after, limit)
	if err != nil {
		return page, fmt.Errorf("usage export: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if withLosses {
		if page.Losses, err = losses(ctx, tx); err != nil {
			return page, err
		}
		if page.CreatedAt, err = created(ctx, tx); err != nil {
			return page, err
		}
	}
	for rows.Next() {
		var r ExportedRecord
		var cost sql.NullFloat64
		var started, ended int64
		if err := rows.Scan(&r.Seq, &r.EntryID, &r.RequestID, &r.Tenant, &r.Model, &r.Status, &r.Outcome, &r.CutShort,
			&r.Accuracy, &r.InputTokens, &r.OutputTokens, &r.ContentEvents, &cost, &r.PriceSource,
			&started, &ended, &r.TraceID, &r.CachedInputTokens); err != nil {
			return page, fmt.Errorf("usage export row: %w", err)
		}
		// A row written before the gateway stored such a name in this form is still in the file as it was.
		r.Model = StorableModel(r.Model)
		if cost.Valid {
			c := cost.Float64
			r.CostUSD = &c
		}
		r.StartedAt = time.Unix(0, started).UTC().Format(time.RFC3339Nano)
		r.EndedAt = time.Unix(0, ended).UTC().Format(time.RFC3339Nano)
		page.Records = append(page.Records, r)
	}
	if err := rows.Err(); err != nil {
		return page, fmt.Errorf("usage export: %w", err)
	}
	return page, nil
}

// ExportHandler serves GET /usage/records?after=N&limit=M, with the recorder's watermark beside the rows.
// A bound that does not parse is refused rather than defaulted, because a cursor read from the wrong place would
// silently skip or repeat rows.
func ExportHandler(s *Store, watermark func() (time.Time, bool)) http.Handler {
	return exportHandler(s, nil, watermark)
}

// exportHandler runs before, when set, ahead of reading the watermark, and fails the request when it fails.
func exportHandler(s *Store, before func(context.Context) error, watermark func() (time.Time, bool)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		after, limit := int64(0), DefaultExportLimit
		if v := r.URL.Query().Get("after"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				http.Error(w, "after must be a non-negative integer", http.StatusBadRequest)
				return
			}
			after = n
		}
		if v := r.URL.Query().Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > MaxExportLimit {
				http.Error(w, "limit must be an integer from 1 to "+strconv.Itoa(MaxExportLimit), http.StatusBadRequest)
				return
			}
			limit = n
		}
		ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
		defer cancel()
		// Losses go into the file first, so a watermark that moved past a lost record is never sent without them.
		if before != nil {
			if err := before(ctx); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		// Read before the snapshot, so every record settled by then is in it.
		wm, wok := watermark()
		if wok {
			// Kept before it is sent, so a restarted process starts at or above every watermark a reader holds.
			// A watermark that cannot be kept is not sent: the request fails, and the reader's mark stays put.
			if err := s.raiseWatermarkFloor(ctx, wm); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		page, err := s.After(ctx, after, limit)
		if wok {
			v := wm.UTC().Format(time.RFC3339Nano)
			page.Watermark = &v
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
	})
}
