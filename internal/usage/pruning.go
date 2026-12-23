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

// pruningSchema holds how far records have been deleted from the file, in one row.
//
// It is created by Open beside the identity table, so the schema version stays where it is.
// A file that has the table and no row has lost nothing; a file without the table was last written by a gateway that
// did not record pruning, and a reader cannot tell what it lost.
// The CHECK keeps it to one row, so the mark can only move, never fork.
const pruningSchema = `CREATE TABLE IF NOT EXISTS ledger_pruning (
	one                      INTEGER NOT NULL PRIMARY KEY CHECK (one = 1),
	pruned_before_unix_nanos INTEGER NOT NULL CHECK (pruned_before_unix_nanos > 0)
) STRICT`

// pruningTrigger moves the mark past the end of every record that is deleted, in the statement that deletes it.
//
// The file keeps the mark itself and not the code that prunes, because the schema version is unchanged and so an
// earlier gateway can still open the file: its retention deletes without knowing of the mark, and the trigger still
// runs.
// The mark is one nanosecond past the latest end deleted, so a period that starts at the mark holds no deleted record.
const pruningTrigger = `CREATE TRIGGER IF NOT EXISTS usage_records_pruned AFTER DELETE ON usage_records
BEGIN
	INSERT OR IGNORE INTO ledger_pruning (one, pruned_before_unix_nanos) VALUES (1, OLD.ended_at_unix_nanos + 1);
	UPDATE ledger_pruning SET pruned_before_unix_nanos = OLD.ended_at_unix_nanos + 1
		WHERE pruned_before_unix_nanos < OLD.ended_at_unix_nanos + 1;
END`

// hasPruningTable reports whether the file records pruning at all.
func hasPruningTable(ctx context.Context, db *sql.DB) (bool, error) {
	var name string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='ledger_pruning'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ensurePruning creates the pruning table and its trigger in a file that lacks them.
//
// A file that already holds records was written by a gateway that pruned without recording it, so what it deleted is
// unknown.
// Its mark starts at the time of this call, which every record it deleted ended before as long as the clock has not
// been set back since.
// The latest end among the records left is taken instead when it is later, which is what a clock set back looks like.
// The oldest record left is no bound at all: retention keeps the newest row whatever its age, so a deleted record may
// have ended at or after it.
// That refuses every earlier period of a file that was in fact never pruned, which is the price of not guessing.
//
// The statements leave a table and a mark that are already there alone, so a second opener that saw neither changes
// nothing.
func (s *Store) ensurePruning() error {
	ctx := context.Background()
	has, err := hasPruningTable(ctx, s.db)
	if err != nil {
		return fmt.Errorf("read usage ledger %s pruning table: %w", s.path, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("usage ledger %s pruning table: %w", s.path, err)
	}
	defer func() { _ = tx.Rollback() }()
	if !has {
		if _, err := tx.ExecContext(ctx, pruningSchema); err != nil {
			return fmt.Errorf("usage ledger %s pruning table: %w", s.path, err)
		}
		var latest sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(ended_at_unix_nanos) FROM usage_records`).Scan(&latest); err != nil {
			return fmt.Errorf("usage ledger %s latest record: %w", s.path, err)
		}
		if latest.Valid {
			_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO ledger_pruning (one, pruned_before_unix_nanos) VALUES (1, ?)`,
				max(time.Now().UnixNano(), latest.Int64+1))
			if err != nil {
				return fmt.Errorf("usage ledger %s pruning mark: %w", s.path, err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, pruningTrigger); err != nil {
		return fmt.Errorf("usage ledger %s pruning trigger: %w", s.path, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("usage ledger %s pruning table: %w", s.path, err)
	}
	return nil
}

// Pruning is what a ledger file says about the records deleted from it.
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
