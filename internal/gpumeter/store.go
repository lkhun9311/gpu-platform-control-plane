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

package gpumeter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	// Registers the pure-Go "sqlite" driver, for the reason internal/usage uses it: the images build with
	// CGO_ENABLED=0.
	_ "modernc.org/sqlite"
)

// schemaVersion is the schema this binary writes and reads; a file at any other version is refused.
const schemaVersion = 1

// schema is version 1.
//
// uid is the primary key so that a re-list, including one by a restarted operator, updates the pod's row rather
// than adding a second one.
// The CHECK constraints encode what an interval means, so a row that contradicts itself cannot be stored and later
// summed as though a pod had held devices for it.
var schema = []string{
	`CREATE TABLE schema_migrations (
		version               INTEGER PRIMARY KEY,
		applied_at_unix_nanos INTEGER NOT NULL
	) STRICT`,
	`CREATE TABLE gpu_intervals (
		uid                   TEXT NOT NULL PRIMARY KEY,
		namespace             TEXT NOT NULL,
		name                  TEXT NOT NULL,
		tenant                TEXT NOT NULL,
		unattributed          TEXT NOT NULL,
		gpus                  INTEGER NOT NULL,
		state                 TEXT NOT NULL,
		started_at_unix_nanos INTEGER NOT NULL,
		ended_at_unix_nanos   INTEGER,
		last_seen_unix_nanos  INTEGER NOT NULL,
		CHECK (length(uid) > 0),
		CHECK (length(namespace) > 0),
		CHECK (length(name) > 0),
		CHECK (unattributed IN ('', 'no_policy', 'multiple_policies', 'empty_tenant')),
		-- The empty tenant is where unattributed time is kept, so a reason and a tenant name exclude each other.
		CHECK ((unattributed = '') = (tenant <> '')),
		CHECK (gpus > 0),
		CHECK (state IN ('open', 'observed', 'unobserved_end')),
		-- Only an observed interval has an end the kubelet wrote.
		CHECK ((state = 'observed') = (ended_at_unix_nanos IS NOT NULL)),
		CHECK (started_at_unix_nanos > 0),
		CHECK (ended_at_unix_nanos IS NULL OR ended_at_unix_nanos >= started_at_unix_nanos),
		CHECK (last_seen_unix_nanos > 0)
	) STRICT`,
	`CREATE INDEX gpu_intervals_started ON gpu_intervals (started_at_unix_nanos)`,
}

// Interval is one pod's row in the ledger.
type Interval struct {
	UID       string
	Namespace string
	Name      string
	Attribution
	GPUs  int64
	State string
	Start time.Time
	// End is zero unless State is StateObserved.
	End time.Time
	// LastSeen is the start of the latest list that recorded the pod before its row closed.
	// For an unobserved_end interval it is the latest moment the pod is known to have held its devices.
	LastSeen time.Time
}

// Store is an open GPU-second ledger.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens the ledger at path for writing, creating it when absent, and refuses one at another schema version.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open gpu meter ledger %s: %w", path, err)
	}
	// One connection serialises the poller's transactions, which is the only writer there is.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// OpenForRead opens an existing ledger read-only.
//
// A missing file is refused rather than read as an empty ledger, because "no GPU time was metered" and "the meter's
// record could not be read" are different facts.
func OpenForRead(path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no gpu meter ledger at %s: this is an unread ledger, not an empty one", path)
		}
		return nil, fmt.Errorf("cannot reach gpu meter ledger %s: %w", path, err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open gpu meter ledger %s read-only: %w", path, err)
	}
	s := &Store{db: db, path: path}
	have, err := s.version()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if have != schemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf("gpu meter ledger %s is at schema version %d and this binary understands %d",
			path, have, schemaVersion)
	}
	return s, nil
}

// Close releases the ledger.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("close gpu meter ledger %s: %w", s.path, err)
	}
	return nil
}

func (s *Store) version() (int, error) {
	var name string
	err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%s is not a gpu meter ledger: it has no schema_migrations table", s.path)
	}
	if err != nil {
		return 0, fmt.Errorf("read gpu meter ledger %s schema: %w", s.path, err)
	}
	var have int
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&have); err != nil {
		return 0, fmt.Errorf("read gpu meter ledger %s schema version: %w", s.path, err)
	}
	return have, nil
}

func (s *Store) migrate() error {
	var name string
	err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("begin gpu meter ledger %s schema: %w", s.path, err)
		}
		for _, stmt := range schema {
			if _, err := tx.Exec(stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("gpu meter ledger %s schema: %w", s.path, err)
			}
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations VALUES (?, ?)`, schemaVersion, time.Now().UnixNano()); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record gpu meter ledger %s schema: %w", s.path, err)
		}
		return tx.Commit()
	}
	if err != nil {
		return fmt.Errorf("read gpu meter ledger %s schema: %w", s.path, err)
	}
	have, err := s.version()
	if err != nil {
		return err
	}
	if have != schemaVersion {
		return fmt.Errorf("gpu meter ledger %s is at schema version %d and this binary understands %d", s.path, have, schemaVersion)
	}
	return nil
}

// ApplyResult is what one list changed in the ledger.
type ApplyResult struct {
	// Upserted is how many observations were written, new or updated.
	Upserted int
	// Gone is how many open intervals became unobserved_end because their pod was no longer listed.
	Gone int
}

// The upserts leave an observed row untouched.
// Its end came from the kubelet once the pod was terminal, and keeping the attribution it was closed with means a
// later policy change cannot move a finished interval to another tenant.
// The start only ever moves earlier, because a restart replaces a container's state and a later list can carry a
// later start for the same pod.
const upsertOpen = `INSERT INTO gpu_intervals (uid, namespace, name, tenant, unattributed, gpus, state,
		started_at_unix_nanos, ended_at_unix_nanos, last_seen_unix_nanos)
	VALUES (?, ?, ?, ?, ?, ?, 'open', ?, NULL, ?)
	ON CONFLICT (uid) DO UPDATE SET
		namespace = excluded.namespace, name = excluded.name, tenant = excluded.tenant,
		unattributed = excluded.unattributed, gpus = excluded.gpus, state = 'open',
		started_at_unix_nanos = MIN(started_at_unix_nanos, excluded.started_at_unix_nanos),
		last_seen_unix_nanos = MAX(last_seen_unix_nanos, excluded.last_seen_unix_nanos)
	WHERE state <> 'observed'`

const upsertObserved = `INSERT INTO gpu_intervals (uid, namespace, name, tenant, unattributed, gpus, state,
		started_at_unix_nanos, ended_at_unix_nanos, last_seen_unix_nanos)
	VALUES (?, ?, ?, ?, ?, ?, 'observed', ?, ?, ?)
	ON CONFLICT (uid) DO UPDATE SET
		namespace = excluded.namespace, name = excluded.name, tenant = excluded.tenant,
		unattributed = excluded.unattributed, gpus = excluded.gpus, state = 'observed',
		started_at_unix_nanos = MIN(started_at_unix_nanos, excluded.started_at_unix_nanos),
		ended_at_unix_nanos = excluded.ended_at_unix_nanos
	WHERE state <> 'observed'`

// Apply records one list in a single transaction.
//
// listedAt must be taken before the list was requested: a pod in the list was running when the apiserver answered,
// which is no earlier than that, so last_seen stays a lower bound of when the pod held its devices.
// listed holds the UID of every pod the list returned, observed or not.
// An open interval whose UID is absent from it becomes unobserved_end; a listed pod that produced no observation,
// such as a terminal one with no finish time yet, keeps its open row, because it has not gone.
func (s *Store) Apply(ctx context.Context, listedAt time.Time, obs []Observation, listed map[string]bool) (ApplyResult, error) {
	var res ApplyResult
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, fmt.Errorf("begin gpu meter apply: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	seen := listedAt.UnixNano()
	for _, o := range obs {
		if o.Terminal {
			_, err = tx.ExecContext(ctx, upsertObserved, o.UID, o.Namespace, o.Name, o.Tenant, o.Unattributed, o.GPUs,
				o.Start.UnixNano(), o.End.UnixNano(), seen)
		} else {
			_, err = tx.ExecContext(ctx, upsertOpen, o.UID, o.Namespace, o.Name, o.Tenant, o.Unattributed, o.GPUs,
				o.Start.UnixNano(), seen)
		}
		if err != nil {
			return res, fmt.Errorf("record pod %s/%s (%s): %w", o.Namespace, o.Name, o.UID, err)
		}
		res.Upserted++
	}

	rows, err := tx.QueryContext(ctx, `SELECT uid FROM gpu_intervals WHERE state = 'open'`)
	if err != nil {
		return res, fmt.Errorf("read open gpu intervals: %w", err)
	}
	var gone []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return res, fmt.Errorf("read open gpu interval: %w", err)
		}
		if !listed[uid] {
			gone = append(gone, uid)
		}
	}
	if err := rows.Close(); err != nil {
		return res, fmt.Errorf("read open gpu intervals: %w", err)
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("read open gpu intervals: %w", err)
	}
	for _, uid := range gone {
		if _, err := tx.ExecContext(ctx, `UPDATE gpu_intervals SET state = 'unobserved_end'
			WHERE uid = ? AND state = 'open'`, uid); err != nil {
			return res, fmt.Errorf("close gone gpu interval %s: %w", uid, err)
		}
		res.Gone++
	}
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("commit gpu meter apply: %w", err)
	}
	return res, nil
}

// Intervals returns every interval that started before to, ordered by UID so that a report over them is the same
// for the same rows.
func (s *Store) Intervals(ctx context.Context, to time.Time) ([]Interval, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT uid, namespace, name, tenant, unattributed, gpus, state,
		started_at_unix_nanos, ended_at_unix_nanos, last_seen_unix_nanos
		FROM gpu_intervals WHERE started_at_unix_nanos < ? ORDER BY uid`, to.UnixNano())
	if err != nil {
		return nil, fmt.Errorf("read gpu intervals from %s: %w", s.path, err)
	}
	defer func() { _ = rows.Close() }()
	var out []Interval
	for rows.Next() {
		var iv Interval
		var start, seen int64
		var end sql.NullInt64
		if err := rows.Scan(&iv.UID, &iv.Namespace, &iv.Name, &iv.Tenant, &iv.Unattributed, &iv.GPUs, &iv.State,
			&start, &end, &seen); err != nil {
			return nil, fmt.Errorf("read gpu interval from %s: %w", s.path, err)
		}
		iv.Start = time.Unix(0, start).UTC()
		if end.Valid {
			iv.End = time.Unix(0, end.Int64).UTC()
		}
		iv.LastSeen = time.Unix(0, seen).UTC()
		out = append(out, iv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read gpu intervals from %s: %w", s.path, err)
	}
	return out, nil
}
