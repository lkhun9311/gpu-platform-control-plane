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
	"net/http"
	"time"
)

// A watermark says every record that ended before it is in the file or counted lost.
// A count kept in process memory never reaches a reader, so without the rows below a loss is invisible downstream:
// the watermark passes the lost record, and an invoice built on that watermark is finalized without it.
// These tables put each loss in the file, as a span of time the file cannot vouch for, and the export page carries
// them, so a reader can refuse to treat that span as complete.
// They are additive and outside the versioned schema, as the identity and floor tables are.
const lossesSchema = `CREATE TABLE IF NOT EXISTS ledger_losses (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	from_unix_nanos INTEGER NOT NULL,
	to_unix_nanos INTEGER NOT NULL,
	records INTEGER NOT NULL,
	reason TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS ledger_created (
	id INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
	unix_nanos INTEGER NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS open_run (
	id INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
	started_unix_nanos INTEGER NOT NULL
) STRICT`

// stampCreated records when this file was first opened by a binary that keeps the time, which a file older than the
// table gets on its next open: later than its true start, so a reader's gap before it is only ever too wide.
// A reader that meets a file for the first time cannot know what an earlier file lost, and every row of this one ended
// after this time, so the span before it is one the file cannot vouch for.
func (s *Store) stampCreated() error {
	if _, err := s.db.Exec(`INSERT INTO ledger_created (id, unix_nanos) VALUES (1, ?) ON CONFLICT (id) DO NOTHING`,
		time.Now().UnixNano()); err != nil {
		return fmt.Errorf("record usage ledger %s creation time: %w", s.path, err)
	}
	return nil
}

// Reasons a loss row gives.
const (
	lossUncleanExit = "a previous process exited without closing the ledger, so its queued records and requests in flight were not written"
	lossCounted     = "records counted lost by the process (a full queue, a failed batch, or requests cut by the exit deadline)"
)

// ExportedLoss is one span the file cannot vouch for: records that ended in [From, To) may be missing from it.
type ExportedLoss struct {
	// ID is the row's id in this file, so a reader can keep each loss once.
	ID   int64  `json:"id"`
	From string `json:"from"`
	To   string `json:"to"`
	// Records is how many records were lost, or -1 when nobody counted them, as after a process was killed.
	Records int64  `json:"records"`
	Reason  string `json:"reason"`
}

func nanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// beginRun marks the file as held by a running process, and first records a loss if the last holder never let go.
// Every record the dead process lost ended at or after floor, the highest watermark it advertised: the watermark never
// passes a record it has not settled, and a request still running ends after every watermark already sent.
func (s *Store) beginRun(ctx context.Context, floor, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin usage ledger %s run: %w", s.path, err)
	}
	defer func() { _ = tx.Rollback() }()
	var started int64
	err = tx.QueryRowContext(ctx, `SELECT started_unix_nanos FROM open_run WHERE id = 1`).Scan(&started)
	switch {
	case err == nil:
		if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_losses (from_unix_nanos, to_unix_nanos, records, reason)
			VALUES (?, ?, -1, ?)`, nanos(floor), lossEnd(floor, now).UnixNano(), lossUncleanExit); err != nil {
			return fmt.Errorf("record usage ledger %s unclean exit: %w", s.path, err)
		}
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("read usage ledger %s run marker: %w", s.path, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO open_run (id, started_unix_nanos) VALUES (1, ?)
		ON CONFLICT (id) DO UPDATE SET started_unix_nanos = excluded.started_unix_nanos`, now.UnixNano()); err != nil {
		return fmt.Errorf("mark usage ledger %s as open: %w", s.path, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage ledger %s run: %w", s.path, err)
	}
	return nil
}

// lossEnd is where a loss that starts at from ends, given the latest time a record it covers may have ended.
// The control API keeps microseconds, rounding to the nearest, so a time it stores is at most one microsecond past
// that time truncated to the microsecond.
// Two microseconds past the later of from and upTo, truncated, is therefore strictly after every stored time the span
// must cover, its own start included, so the span never arrives empty or ending on the record it is for.
// A dead process's clock may have run ahead of this one's, and records it lost beyond the bound are then outside the
// span; the span cannot say more than this process knows.
func lossEnd(from, upTo time.Time) time.Time {
	if upTo.Before(from) {
		upTo = from
	}
	return upTo.Truncate(time.Microsecond).Add(2 * time.Microsecond)
}

func (s *Store) recordLoss(ctx context.Context, from, upTo time.Time, records int64, reason string) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO ledger_losses (from_unix_nanos, to_unix_nanos, records, reason)
		VALUES (?, ?, ?, ?)`, nanos(from), lossEnd(from, upTo).UnixNano(), records, reason); err != nil {
		return fmt.Errorf("record usage ledger %s loss: %w", s.path, err)
	}
	return nil
}

func (s *Store) endRun(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM open_run`); err != nil {
		return fmt.Errorf("mark usage ledger %s as closed: %w", s.path, err)
	}
	return nil
}

// created reads the file's creation time in q's snapshot.
func created(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (string, error) {
	var n int64
	if err := q.QueryRowContext(ctx, `SELECT unix_nanos FROM ledger_created WHERE id = 1`).Scan(&n); err != nil {
		return "", fmt.Errorf("usage export creation time: %w", err)
	}
	return time.Unix(0, n).UTC().Format(time.RFC3339Nano), nil
}

// losses reads every loss row in q's snapshot, oldest first.
func losses(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) ([]ExportedLoss, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, from_unix_nanos, to_unix_nanos, records, reason FROM ledger_losses ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("usage export losses: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []ExportedLoss{}
	for rows.Next() {
		var l ExportedLoss
		var from, to int64
		if err := rows.Scan(&l.ID, &from, &to, &l.Records, &l.Reason); err != nil {
			return nil, fmt.Errorf("usage export loss row: %w", err)
		}
		l.From = time.Unix(0, from).UTC().Format(time.RFC3339Nano)
		l.To = time.Unix(0, to).UTC().Format(time.RFC3339Nano)
		out = append(out, l)
	}
	return out, rows.Err()
}

// RecordLosses writes a loss row for every record counted lost since the last call, and only then lets Watermark move.
// The row starts at the last watermark handed out, which Watermark has held since the first of those records was
// counted, so every one of them ended at or after it.
// Overlapping exports take turns here, so each loss is written and counted recorded once.
func (r *Recorder) RecordLosses(ctx context.Context, s *Store) error {
	r.lossMu.Lock()
	defer r.lossMu.Unlock()
	r.acct.Lock()
	n, from, latest := r.lost-r.lossRecorded, r.reported, r.latestEnd
	r.acct.Unlock()
	if n <= 0 {
		return nil
	}
	// A record stamped before the clock stepped back ended after the clock's reading now, and the span must cover it.
	upTo := r.clock().Round(0)
	if latest.After(upTo) {
		upTo = latest
	}
	if err := s.recordLoss(ctx, from, upTo, n, lossCounted); err != nil {
		return err
	}
	r.acct.Lock()
	r.lossRecorded += n
	r.acct.Unlock()
	return nil
}

// EndRun is the clean end of a process's hold on the file: pending losses are written, then the marker is cleared.
// It is called only after the writer finished; a process whose writer did not finish leaves the marker, and the next
// start records the loss from the floor instead.
// A process whose start could not record the exit before it leaves the marker too, so that exit is not forgotten.
func (r *Recorder) EndRun(ctx context.Context, s *Store) error {
	if err := r.RecordLosses(ctx, s); err != nil {
		return err
	}
	if !r.runBegun {
		return nil
	}
	return s.endRun(ctx)
}

// RecorderExportHandler is ExportHandler for a live recorder: losses it counted are in the file before any page that
// could carry a watermark past them.
func RecorderExportHandler(s *Store, r *Recorder) http.Handler {
	return exportHandler(s, func(ctx context.Context) error { return r.RecordLosses(ctx, s) }, r.Watermark)
}
