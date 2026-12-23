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
)

// pruningSchema holds how far retention has deleted, in one row.
//
// It is created by Open beside the identity table, so the schema version stays where it is.
// A file that has the table and no row was never pruned; a file without the table was last written by a gateway that
// did not record pruning, and a reader cannot tell what it lost.
// The CHECK keeps it to one row, so the mark can only move, never fork.
const pruningSchema = `CREATE TABLE ledger_pruning (
	one                      INTEGER NOT NULL PRIMARY KEY CHECK (one = 1),
	pruned_before_unix_nanos INTEGER NOT NULL CHECK (pruned_before_unix_nanos > 0)
) STRICT`

// movePruningMark raises the mark to a later time and leaves it alone for an earlier one.
const movePruningMark = `INSERT INTO ledger_pruning (one, pruned_before_unix_nanos) VALUES (1, ?)
	ON CONFLICT (one) DO UPDATE SET pruned_before_unix_nanos = excluded.pruned_before_unix_nanos
	WHERE excluded.pruned_before_unix_nanos > ledger_pruning.pruned_before_unix_nanos`

// hasPruningTable reports whether the file records pruning at all.
func hasPruningTable(ctx context.Context, db *sql.DB) (bool, error) {
	var name string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='ledger_pruning'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ensurePruning creates the pruning table in a file that lacks it.
//
// A file that already holds records was written by a gateway that pruned without recording it, so what it deleted is
// unknown.
// Its mark starts at the end of its oldest record: Prune deletes every record older than its cutoff but the newest,
// so nothing that ended before the oldest one left can be shown to be complete.
// That refuses the first period of a file that was in fact never pruned, which is the price of not guessing.
func (s *Store) ensurePruning() error {
	ctx := context.Background()
	has, err := hasPruningTable(ctx, s.db)
	if err != nil {
		return fmt.Errorf("read usage ledger %s pruning table: %w", s.path, err)
	}
	if has {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("usage ledger %s pruning table: %w", s.path, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, pruningSchema); err != nil {
		return fmt.Errorf("usage ledger %s pruning table: %w", s.path, err)
	}
	var oldest sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MIN(ended_at_unix_nanos) FROM usage_records`).Scan(&oldest); err != nil {
		return fmt.Errorf("usage ledger %s oldest record: %w", s.path, err)
	}
	if oldest.Valid {
		if _, err := tx.ExecContext(ctx, movePruningMark, oldest.Int64); err != nil {
			return fmt.Errorf("usage ledger %s pruning mark: %w", s.path, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("usage ledger %s pruning table: %w", s.path, err)
	}
	return nil
}

// recordPruned moves the mark up to before inside the transaction that deleted the rows.
// Written with the delete, a crash leaves both or neither, so rows are never gone without the mark that says so.
func recordPruned(ctx context.Context, tx *sql.Tx, before time.Time) error {
	_, err := tx.ExecContext(ctx, movePruningMark, before.UnixNano())
	return err
}

// Pruning is what a ledger file says about the records retention has deleted from it.
type Pruning struct {
	// Recorded is false for a file no gateway that records pruning has opened, whose losses are unknown.
	Recorded bool
	// Pruned is set when records that ended before Before may be missing from the file.
	Pruned bool
	Before time.Time
}

// Pruning reads the file's pruning mark.
func (s *Store) Pruning(ctx context.Context) (Pruning, error) {
	has, err := hasPruningTable(ctx, s.db)
	if err != nil {
		return Pruning{}, fmt.Errorf("read usage ledger %s pruning table: %w", s.path, err)
	}
	if !has {
		return Pruning{}, nil
	}
	var nanos int64
	err = s.db.QueryRowContext(ctx, `SELECT pruned_before_unix_nanos FROM ledger_pruning`).Scan(&nanos)
	if errors.Is(err, sql.ErrNoRows) {
		return Pruning{Recorded: true}, nil
	}
	if err != nil {
		return Pruning{}, fmt.Errorf("read usage ledger %s pruning mark: %w", s.path, err)
	}
	return Pruning{Recorded: true, Pruned: true, Before: time.Unix(0, nanos).UTC()}, nil
}
