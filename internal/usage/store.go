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
	"database/sql"
	"errors"
	"fmt"
	"time"

	// Registers the pure-Go "sqlite" driver, for the same reason internal/ledger uses it: the images build with
	// CGO_ENABLED=0.
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Outcomes a record can have.
const (
	// OutcomeCompleted is a response a backend sent to its end: a stream that reached [DONE] or a finish_reason, or a
	// whole JSON body.
	OutcomeCompleted = "completed"
	// OutcomeCutShort is a response that started and ended before its upstream finished it.
	OutcomeCutShort = "cut_short"
	// OutcomeIncomplete is a stream that ended with a success status but without [DONE] or a finish_reason.
	// It is also a response the engine aborted: it ends as a finished one does, with finish_reason "abort", and is not whole.
	// The HTTP status went out before the first token, so it cannot say whether the engine finished.
	OutcomeIncomplete = "incomplete"
	// OutcomeRefused is a request the gateway answered itself without handing it to a backend.
	OutcomeRefused = "refused"
	// OutcomeFailed is a request handed to a backend that ended in an error status.
	OutcomeFailed = "failed"
)

// How far a record's token counts can be trusted.
const (
	// AccuracyEngineFinal is the engine's usage object on a response that ended properly.
	AccuracyEngineFinal = "engine_final"
	// AccuracyEnginePartial is the last running usage object of a stream that did not end properly, or of one that ended
	// without a count of the whole request.
	// It is the engine's count of what it had produced by then, so it is a lower bound of what was served.
	AccuracyEnginePartial = "engine_partial"
	// AccuracyEstimated is a stream with no usage object: only its content events were counted, and they are kept
	// apart from tokens because an engine may pack several tokens into one event.
	AccuracyEstimated = "estimated"
	// AccuracyUnknown is a response that carried nothing the meter could read.
	AccuracyUnknown = "unknown"
)

// Limits on what one record may hold, enforced again by the schema.
const (
	// MaxIDBytes bounds the request id and model name, which come from the caller.
	MaxIDBytes = 256
	// MaxTokens bounds one request's token count.
	// It is far above any context length served today and far below where a sum of them could overflow, so a count
	// past it is a broken usage object rather than a big request.
	MaxTokens = 100_000_000
)

// schemaVersion is the schema this binary writes and reads; a file at any other version is refused.
// Version 1 summed counted events into tokens and priced records at report time, so its rows cannot be read as
// version 2's.
// The request's trace id is an added column, not a new version, so a gateway rolled back to a build without it still
// opens the file and writes rows that take the column's default.
const schemaVersion = 2

// traceIDMarkedVersion is the version earlier builds of this change wrote when they added the trace id column.
// Its rows are version 2 rows with that column, so such a file is read and written the same way.
const traceIDMarkedVersion = 3

// traceIDColumn is the column a version 2 file gains, written once so a fresh file and an extended one cannot differ.
// The empty string is a request with no sampled trace, so a billed row never depends on whether tracing was on.
const traceIDColumn = `trace_id TEXT NOT NULL DEFAULT '' CHECK (trace_id = '' OR (length(trace_id) = 32 AND trace_id NOT GLOB '*[^0-9a-f]*'))`

// cachedInputColumn is the second column a version 2 file gains, added in the same way and for the same reason.
// NULL is a request whose engine did not report the count, which is not the same as a miss.
const cachedInputColumn = `cached_input_tokens INTEGER CHECK (cached_input_tokens IS NULL OR
	(cached_input_tokens BETWEEN 0 AND input_tokens AND accuracy IN ('engine_final', 'engine_partial')))`

// addedColumns are the columns a file from an earlier build may lack.
var addedColumns = []struct{ name, definition string }{
	{"trace_id", traceIDColumn},
	{"cached_input_tokens", cachedInputColumn},
}

// schema is version 3.
//
// entry_id is the primary key so that a write retried after an ambiguous commit leaves one row, not two.
// The CHECK constraints encode what a record means, so a row that contradicts itself cannot be stored and later
// summed as though something had reported it.
// cost_usd is fixed when the record is written, with the price it was computed from, so a later price table does not
// rewrite what an earlier request cost; NULL means unknown, which is not the same as 0.
var schema = []string{
	`CREATE TABLE schema_migrations (
		version               INTEGER PRIMARY KEY,
		applied_at_unix_nanos INTEGER NOT NULL
	) STRICT`,
	`CREATE TABLE usage_records (
		entry_id              TEXT NOT NULL PRIMARY KEY,
		request_id            TEXT NOT NULL,
		tenant                TEXT NOT NULL,
		model                 TEXT NOT NULL,
		status                INTEGER NOT NULL,
		outcome               TEXT NOT NULL,
		cut_short             TEXT NOT NULL,
		accuracy              TEXT NOT NULL,
		input_tokens          INTEGER NOT NULL,
		output_tokens         INTEGER NOT NULL,
		content_events        INTEGER NOT NULL,
		cost_usd              REAL,
		price_source          TEXT NOT NULL,
		started_at_unix_nanos INTEGER NOT NULL,
		ended_at_unix_nanos   INTEGER NOT NULL,
		` + traceIDColumn + `,
		` + cachedInputColumn + `,
		CHECK (length(entry_id) > 0),
		CHECK (length(tenant) BETWEEN 1 AND 256),
		CHECK (length(CAST(request_id AS BLOB)) <= 256),
		CHECK (length(CAST(model AS BLOB)) <= 256),
		CHECK (status BETWEEN 100 AND 599),
		CHECK (outcome IN ('completed', 'cut_short', 'incomplete', 'refused', 'failed')),
		CHECK ((outcome = 'cut_short') = (cut_short <> '')),
		CHECK (accuracy IN ('engine_final', 'engine_partial', 'estimated', 'unknown')),
		CHECK (input_tokens BETWEEN 0 AND 100000000),
		CHECK (output_tokens BETWEEN 0 AND 100000000),
		CHECK (content_events BETWEEN 0 AND 100000000),
		-- Only the engine's own count is a token count.
		CHECK (accuracy IN ('engine_final', 'engine_partial') OR (input_tokens = 0 AND output_tokens = 0)),
		CHECK (accuracy = 'estimated' OR content_events = 0),
		CHECK (cost_usd IS NULL OR (cost_usd >= 0 AND accuracy IN ('engine_final', 'engine_partial'))),
		CHECK ((cost_usd IS NULL) = (price_source = '')),
		-- A request the gateway refused never reached an engine, so it cannot have been served a token.
		CHECK (outcome <> 'refused' OR (accuracy = 'unknown' AND cost_usd IS NULL)),
		CHECK (started_at_unix_nanos > 0),
		CHECK (ended_at_unix_nanos >= started_at_unix_nanos)
	) STRICT`,
	`CREATE INDEX usage_records_ended ON usage_records (ended_at_unix_nanos)`,
}

// Record is one request's entry in the usage ledger.
type Record struct {
	// EntryID identifies this handling of the request.
	// It is minted by the gateway, not taken from the caller's X-Request-Id, because a client that reuses its id on a
	// retry was served twice and is recorded twice.
	EntryID   string
	RequestID string
	Tenant    string
	Model     string
	Status    int
	Outcome   string
	CutShort  string
	Accuracy  string
	// InputTokens and OutputTokens are the engine's counts, and zero unless Accuracy is an engine one.
	InputTokens  int64
	OutputTokens int64
	// CachedInputTokens is how many of InputTokens came from the engine's prefix cache; nil when it did not say.
	CachedInputTokens *int64
	// ContentEvents is how many content events reached the client, kept only for an estimated record.
	ContentEvents int64
	// CostUSD is the cost at the price in force when the request was recorded; nil when unknown.
	CostUSD *float64
	// PriceSource is the price table entry's source, empty when CostUSD is nil.
	PriceSource string
	StartedAt   time.Time
	EndedAt     time.Time
	// TraceID is the W3C trace id of the request's span, lower-case hex, or empty when the request had no trace.
	// It is what lets a reader of the ledger, and of every copy made from it, find the request's trace.
	TraceID string
}

// Store is an open usage ledger.
type Store struct {
	db   *sql.DB
	path string
	// id is the file's identity, which an export reader keys its cursor by.
	id string
	// noTraceID marks a file opened read-only from before the trace id column, whose rows read as having no trace.
	// A file Open returns always has the column, so the zero value is right for the writer.
	noTraceID bool
	// noCachedInput marks such a file from before the cached input count, whose rows read as not reported.
	noCachedInput bool
}

// maxOpenConns bounds the connections the ledger holds: one writer, and a few report readers that WAL lets run beside
// it.
// Without a bound, a burst of report requests opens a connection each and they all contend for the same file.
const maxOpenConns = 4

// Open opens the usage ledger at path, creating it when absent, and refuses one at another schema version.
func Open(path string) (*Store, error) {
	// WAL lets the read endpoint query while the writer appends.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, fmt.Errorf("open usage ledger %s: %w", path, err)
	}
	db.SetMaxOpenConns(maxOpenConns)
	s := &Store{db: db, path: path}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.ensureIdentity(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(watermarkFloorSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("usage ledger %s watermark floor table: %w", path, err)
	}
	if _, err := db.Exec(lossesSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("usage ledger %s loss tables: %w", path, err)
	}
	if err := s.stampCreated(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.ensurePruning(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close releases the ledger.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("close usage ledger %s: %w", s.path, err)
	}
	return nil
}

func (s *Store) migrate() error {
	var name string
	err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("begin usage ledger %s schema: %w", s.path, err)
		}
		for _, stmt := range schema {
			if _, err := tx.Exec(stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("usage ledger %s schema: %w", s.path, err)
			}
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations VALUES (?, ?)`, schemaVersion, time.Now().UnixNano()); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record usage ledger %s schema: %w", s.path, err)
		}
		return tx.Commit()
	}
	if err != nil {
		return fmt.Errorf("read usage ledger %s schema: %w", s.path, err)
	}
	var have int
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&have); err != nil {
		return fmt.Errorf("read usage ledger %s schema version: %w", s.path, err)
	}
	if have != schemaVersion && have != traceIDMarkedVersion {
		return fmt.Errorf("usage ledger %s is at schema version %d and this binary understands %d", s.path, have, schemaVersion)
	}
	return s.addColumns()
}

// addColumns adds the columns a file lacks and leaves the version alone.
// A gateway rolled forward keeps its ledger, and with it the rows the control API has not read yet.
// ALTER TABLE is one statement, so a crash leaves a column either added with its check or absent.
func (s *Store) addColumns() error {
	for _, c := range addedColumns {
		has, err := hasColumn(s.db, c.name)
		if err != nil {
			return fmt.Errorf("read usage ledger %s columns: %w", s.path, err)
		}
		if has {
			continue
		}
		if _, err := s.db.Exec(`ALTER TABLE usage_records ADD COLUMN ` + c.definition); err != nil {
			return fmt.Errorf("usage ledger %s add the column %s: %w", s.path, c.name, err)
		}
	}
	return nil
}

// hasColumn reports whether the file's usage_records table has the column.
func hasColumn(db *sql.DB, name string) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('usage_records') WHERE name = ?`, name).Scan(&n)
	return n == 1, err
}

// ErrCommitUnknown wraps a failed commit.
// SQLite can report a commit failed after it reached the disk, so the rows the batch inserted may or may not be there.
var ErrCommitUnknown = errors.New("usage append commit failed and may have landed")

// RecordError is a failure to insert one record of a batch, which rolls the whole batch back.
type RecordError struct {
	// Index is the record's position in the batch.
	Index int
	// Permanent is true when the record itself is at fault, so writing it again can never succeed.
	Permanent bool
	Err       error
}

func (e *RecordError) Error() string { return fmt.Sprintf("usage record %d: %v", e.Index, e.Err) }
func (e *RecordError) Unwrap() error { return e.Err }

// permanent reports whether err is the record's own fault, a constraint it violates, rather than the database's.
func permanent(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_CONSTRAINT
}

// Append writes records in one transaction and reports, per record, whether it was new.
//
// A record whose entry is already present is skipped, not added again.
// The writer retries a batch whose commit failed, and a commit can fail after it reached the disk, so without this
// the retry would store the same tokens twice.
// On a failed commit the per-record result is still returned, wrapped in ErrCommitUnknown, so the writer knows which
// records that attempt had inserted.
func (s *Store) Append(recs []Record) ([]bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin usage append: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO usage_records (entry_id, request_id, tenant, model, status, outcome, cut_short,
		accuracy, input_tokens, output_tokens, content_events, cost_usd, price_source,
		started_at_unix_nanos, ended_at_unix_nanos, trace_id, cached_input_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (entry_id) DO NOTHING`)
	if err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("prepare usage append: %w", err)
	}
	inserted := make([]bool, len(recs))
	for i, r := range recs {
		var cost any
		if r.CostUSD != nil {
			cost = *r.CostUSD
		}
		var cached any
		if r.CachedInputTokens != nil {
			cached = *r.CachedInputTokens
		}
		res, err := stmt.Exec(r.EntryID, r.RequestID, r.Tenant, r.Model, r.Status, r.Outcome, r.CutShort,
			r.Accuracy, r.InputTokens, r.OutputTokens, r.ContentEvents, cost, r.PriceSource,
			r.StartedAt.UnixNano(), r.EndedAt.UnixNano(), r.TraceID, cached)
		if err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return nil, &RecordError{Index: i, Permanent: permanent(err), Err: err}
		}
		n, err := res.RowsAffected()
		if err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return nil, &RecordError{Index: i, Err: err}
		}
		inserted[i] = n == 1
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		return inserted, fmt.Errorf("%w: %w", ErrCommitUnknown, err)
	}
	return inserted, nil
}

// Prune deletes the records that ended before before, and reports how many it deleted.
//
// It always keeps the row with the highest rowid.
// SQLite numbers a new row one past the highest rowid present, so deleting that row would let the next rows reuse
// numbers an export reader's cursor has already passed, and the reader would skip them.
// Keeping it makes rowid strictly increasing for the life of the file, at the price of one row outliving the retention.
//
// The file itself records how far the delete reached, through the trigger ensurePruning installs.
// Without that mark an invoice of a period retention had already reached summed the rows left and looked complete.
func (s *Store) Prune(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM usage_records WHERE ended_at_unix_nanos < ?
		AND rowid < (SELECT MAX(rowid) FROM usage_records)`, before.UnixNano())
	if err != nil {
		return 0, fmt.Errorf("prune usage ledger %s: %w", s.path, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("prune usage ledger %s: %w", s.path, err)
	}
	return n, nil
}

// HourlyRow is one tenant's use of one model in one hour.
type HourlyRow struct {
	Tenant     string    `json:"tenant"`
	Model      string    `json:"model"`
	HourStart  time.Time `json:"hourStart"`
	Requests   int64     `json:"requests"`
	Completed  int64     `json:"completed"`
	CutShort   int64     `json:"cutShort"`
	Incomplete int64     `json:"incomplete"`
	Refused    int64     `json:"refused"`
	Failed     int64     `json:"failed"`
	// The four accuracy counts say how much of the row the token totals cover: only engine records carry tokens.
	EngineFinal   int64 `json:"engineFinal"`
	EnginePartial int64 `json:"enginePartial"`
	Estimated     int64 `json:"estimated"`
	Unknown       int64 `json:"unknown"`
	InputTokens   int64 `json:"inputTokens"`
	OutputTokens  int64 `json:"outputTokens"`
	// ContentEvents is the content events of the estimated records, which are not tokens and are not priced.
	ContentEvents int64 `json:"contentEvents"`
	// CostUSD is the sum of the priced records' costs, null when no record in the row was priced.
	CostUSD *float64 `json:"costUSD"`
	// Unpriced is how many engine records had no price, so CostUSD leaves their tokens out.
	Unpriced int64 `json:"unpriced"`
}

// Hourly aggregates the records that ended in [from, to) by tenant, model and the hour they ended in.
// A request is counted in the hour it ended, because that is when its tokens were all served.
func (s *Store) Hourly(ctx context.Context, from, to time.Time) ([]HourlyRow, error) {
	const hour = int64(time.Hour)
	rows, err := s.db.QueryContext(ctx, `SELECT tenant, model, ended_at_unix_nanos / ? AS h, COUNT(*),
		SUM(outcome = 'completed'), SUM(outcome = 'cut_short'), SUM(outcome = 'incomplete'), SUM(outcome = 'refused'),
		SUM(outcome = 'failed'),
		SUM(accuracy = 'engine_final'), SUM(accuracy = 'engine_partial'), SUM(accuracy = 'estimated'),
		SUM(accuracy = 'unknown'),
		SUM(input_tokens), SUM(output_tokens), SUM(content_events), SUM(cost_usd),
		SUM(accuracy IN ('engine_final', 'engine_partial') AND cost_usd IS NULL)
		FROM usage_records WHERE ended_at_unix_nanos >= ? AND ended_at_unix_nanos < ?
		GROUP BY tenant, model, h ORDER BY h, tenant, model`, hour, from.UnixNano(), to.UnixNano())
	if err != nil {
		return nil, fmt.Errorf("aggregate usage: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []HourlyRow
	for rows.Next() {
		var r HourlyRow
		var h int64
		var cost sql.NullFloat64
		if err := rows.Scan(&r.Tenant, &r.Model, &h, &r.Requests, &r.Completed, &r.CutShort, &r.Incomplete, &r.Refused,
			&r.Failed, &r.EngineFinal, &r.EnginePartial, &r.Estimated, &r.Unknown,
			&r.InputTokens, &r.OutputTokens, &r.ContentEvents, &cost, &r.Unpriced); err != nil {
			return nil, fmt.Errorf("aggregate usage row: %w", err)
		}
		if cost.Valid {
			c := cost.Float64
			r.CostUSD = &c
		}
		r.HourStart = time.Unix(0, h*hour).UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("aggregate usage: %w", err)
	}
	return out, nil
}
