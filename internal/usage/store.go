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
	"database/sql"
	"errors"
	"fmt"
	"time"

	// Registers the pure-Go "sqlite" driver, for the same reason internal/ledger uses it: the images build with
	// CGO_ENABLED=0.
	_ "modernc.org/sqlite"
)

// Outcomes a record can have.
const (
	// OutcomeCompleted is a response a backend sent to its end.
	OutcomeCompleted = "completed"
	// OutcomeCutShort is a response that started and ended before its upstream finished it.
	OutcomeCutShort = "cut_short"
	// OutcomeRefused is a request the gateway answered itself without handing it to a backend.
	OutcomeRefused = "refused"
	// OutcomeFailed is a request handed to a backend that ended in an error status.
	OutcomeFailed = "failed"
)

// schemaVersion is the schema this binary writes and reads; a file at any other version is refused.
const schemaVersion = 1

// schema is version 1.
//
// entry_id is the primary key so that a write retried after an ambiguous commit leaves one row, not two.
// The CHECK constraints encode what a record means, so a row that contradicts itself cannot be stored and later
// summed as though something had reported it.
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
		input_tokens          INTEGER NOT NULL,
		output_tokens         INTEGER NOT NULL,
		usage_source          TEXT NOT NULL,
		started_at_unix_nanos INTEGER NOT NULL,
		ended_at_unix_nanos   INTEGER NOT NULL,
		CHECK (length(entry_id) > 0),
		CHECK (length(tenant) > 0),
		CHECK (status BETWEEN 100 AND 599),
		CHECK (outcome IN ('completed', 'cut_short', 'refused', 'failed')),
		CHECK ((outcome = 'cut_short') = (cut_short <> '')),
		CHECK (input_tokens >= 0),
		CHECK (output_tokens >= 0),
		CHECK (usage_source IN ('engine', 'counted', 'none')),
		-- A request the gateway refused never reached an engine, so it cannot have been served a token.
		CHECK (outcome <> 'refused' OR (input_tokens = 0 AND output_tokens = 0)),
		CHECK (started_at_unix_nanos > 0),
		CHECK (ended_at_unix_nanos >= started_at_unix_nanos)
	) STRICT`,
	`CREATE INDEX usage_records_ended ON usage_records (ended_at_unix_nanos)`,
}

// Record is one request's entry in the usage ledger.
type Record struct {
	// EntryID identifies this handling of the request.
	// It is minted by the gateway, not taken from the caller's X-Request-Id, because a client that reuses its id on a
	// retry was served twice and must be billed twice.
	EntryID      string
	RequestID    string
	Tenant       string
	Model        string
	Status       int
	Outcome      string
	CutShort     string
	InputTokens  int64
	OutputTokens int64
	UsageSource  string
	StartedAt    time.Time
	EndedAt      time.Time
}

// Store is an open usage ledger.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens the usage ledger at path, creating it when absent, and refuses one at another schema version.
func Open(path string) (*Store, error) {
	// WAL lets the read endpoint query while the writer appends.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, fmt.Errorf("open usage ledger %s: %w", path, err)
	}
	s := &Store{db: db, path: path}
	if err := s.migrate(); err != nil {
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
	if have != schemaVersion {
		return fmt.Errorf("usage ledger %s is at schema version %d and this binary understands %d", s.path, have, schemaVersion)
	}
	return nil
}

// Append writes records in one transaction and reports how many were new.
//
// A record whose entry is already present is skipped, not added again.
// The writer retries a batch whose commit failed, and a commit can fail after it reached the disk, so without this
// the retry would count the same tokens twice.
func (s *Store) Append(recs []Record) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin usage append: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO usage_records (entry_id, request_id, tenant, model, status, outcome, cut_short,
		input_tokens, output_tokens, usage_source, started_at_unix_nanos, ended_at_unix_nanos)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (entry_id) DO NOTHING`)
	if err != nil {
		_ = tx.Rollback()
		return 0, fmt.Errorf("prepare usage append: %w", err)
	}
	added := 0
	for _, r := range recs {
		res, err := stmt.Exec(r.EntryID, r.RequestID, r.Tenant, r.Model, r.Status, r.Outcome, r.CutShort,
			r.InputTokens, r.OutputTokens, r.UsageSource, r.StartedAt.UnixNano(), r.EndedAt.UnixNano())
		if err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return 0, fmt.Errorf("append usage record %s: %w", r.EntryID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return 0, fmt.Errorf("append usage record %s: %w", r.EntryID, err)
		}
		added += int(n)
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit usage append: %w", err)
	}
	return added, nil
}

// HourlyRow is one tenant's use of one model in one hour.
type HourlyRow struct {
	Tenant    string    `json:"tenant"`
	Model     string    `json:"model"`
	HourStart time.Time `json:"hourStart"`
	Requests  int64     `json:"requests"`
	Completed int64     `json:"completed"`
	CutShort  int64     `json:"cutShort"`
	Refused   int64     `json:"refused"`
	Failed    int64     `json:"failed"`
	// WithoutEngineUsage counts records whose tokens were counted by the gateway or are unknown, so a reader can see
	// how much of the total is not the engine's own count.
	WithoutEngineUsage int64 `json:"withoutEngineUsage"`
	InputTokens        int64 `json:"inputTokens"`
	OutputTokens       int64 `json:"outputTokens"`
}

// Hourly aggregates the records that ended in [from, to) by tenant, model and the hour they ended in.
// A request is billed in the hour it ended, because that is when its tokens were all served.
func (s *Store) Hourly(from, to time.Time) ([]HourlyRow, error) {
	const hour = int64(time.Hour)
	rows, err := s.db.Query(`SELECT tenant, model, ended_at_unix_nanos / ? AS h, COUNT(*),
		SUM(outcome = 'completed'), SUM(outcome = 'cut_short'), SUM(outcome = 'refused'), SUM(outcome = 'failed'),
		SUM(usage_source <> 'engine'), SUM(input_tokens), SUM(output_tokens)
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
		if err := rows.Scan(&r.Tenant, &r.Model, &h, &r.Requests, &r.Completed, &r.CutShort, &r.Refused, &r.Failed,
			&r.WithoutEngineUsage, &r.InputTokens, &r.OutputTokens); err != nil {
			return nil, fmt.Errorf("aggregate usage row: %w", err)
		}
		r.HourStart = time.Unix(0, h*hour).UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("aggregate usage: %w", err)
	}
	return out, nil
}
