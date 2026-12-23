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
// It is created by the first Prune that deletes something, as the identity table is created by the first Open, so the
// schema version stays where it is and a file never pruned has no such table.
// The CHECK keeps it to one row, so the mark can only move, never fork.
const pruningSchema = `CREATE TABLE IF NOT EXISTS ledger_pruning (
	one                      INTEGER NOT NULL PRIMARY KEY CHECK (one = 1),
	pruned_before_unix_nanos INTEGER NOT NULL CHECK (pruned_before_unix_nanos > 0)
) STRICT`

// recordPruned moves the mark up to before inside the transaction that deleted the rows.
// Written with the delete, a crash leaves both or neither, so rows are never gone without the mark that says so.
func recordPruned(ctx context.Context, tx *sql.Tx, before time.Time) error {
	if _, err := tx.ExecContext(ctx, pruningSchema); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO ledger_pruning (one, pruned_before_unix_nanos) VALUES (1, ?)
		ON CONFLICT (one) DO UPDATE SET pruned_before_unix_nanos = excluded.pruned_before_unix_nanos
		WHERE excluded.pruned_before_unix_nanos > ledger_pruning.pruned_before_unix_nanos`, before.UnixNano())
	return err
}

// prunedBefore reads the mark: the latest cutoff a Prune that deleted rows ran with, and false when none has.
// Records that ended before it may be missing from the file.
// A file pruned only by a gateway from before the mark existed reads as never pruned, which nothing here can tell apart.
func prunedBefore(ctx context.Context, q *sql.DB) (time.Time, bool, error) {
	var name string
	err := q.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='ledger_pruning'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read usage ledger pruning table: %w", err)
	}
	var nanos int64
	err = q.QueryRowContext(ctx, `SELECT pruned_before_unix_nanos FROM ledger_pruning`).Scan(&nanos)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read usage ledger pruning mark: %w", err)
	}
	return time.Unix(0, nanos).UTC(), true, nil
}

// PrunedBefore is the time before which retention has deleted records from this file, and false when it never has.
func (s *Store) PrunedBefore(ctx context.Context) (time.Time, bool, error) {
	return prunedBefore(ctx, s.db)
}
