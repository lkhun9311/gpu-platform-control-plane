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
	"math"
	"net/url"
	"os"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"

	// Registers the pure-Go "sqlite" driver, for the reason internal/usage uses it: the images build with
	// CGO_ENABLED=0.
	// Named because Apply reads its error codes.
	"modernc.org/sqlite"
)

// schemaVersion is the schema this binary writes and reads; a file at any other version is refused.
//
// Version 1 was the layout of two earlier unreleased builds of this package, one without the meter marker and one
// with it.
// Neither left this branch's tests, so no version-1 ledger exists in the field and none is migrated; the bump only
// makes such a file refuse by version instead of failing later on a missing column.
//
// Version 3 adds the tables of schemaV3 and changes no existing one, so a version-2 file is migrated in place.
const schemaVersion = 3

// DefaultMaxListGap is how far apart two complete lists may be and still count as unbroken listing.
// It is four of the default 15 s intervals, a setting and not a measurement.
const DefaultMaxListGap = time.Minute

// ledgerKind marks a file as this meter's ledger.
// internal/ledger and internal/usage also keep a schema_migrations table at a low version, so the version alone
// cannot tell their files from this one.
const ledgerKind = "gpu-second-meter"

// schema is version 2, the tables every version since has kept as they are.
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
	`CREATE TABLE meter_meta (
		key   TEXT NOT NULL PRIMARY KEY,
		value TEXT NOT NULL
	) STRICT`,
	`CREATE TABLE gpu_intervals (
		uid                           TEXT NOT NULL PRIMARY KEY,
		namespace                     TEXT NOT NULL,
		name                          TEXT NOT NULL,
		tenant                        TEXT NOT NULL,
		unattributed                  TEXT NOT NULL,
		gpus                          INTEGER NOT NULL,
		state                         TEXT NOT NULL,
		started_at_unix_nanos         INTEGER NOT NULL,
		ended_at_unix_nanos           INTEGER,
		last_seen_running_unix_nanos  INTEGER,
		start_incomplete              INTEGER NOT NULL,
		policy_changed                INTEGER NOT NULL,
		CHECK (length(uid) > 0),
		CHECK (length(namespace) > 0),
		CHECK (length(name) > 0),
		CHECK (unattributed IN ('', 'no_policy', 'multiple_policies', 'empty_tenant')),
		-- The empty tenant is where unattributed time is kept, so a reason and a tenant name exclude each other.
		CHECK ((unattributed = '') = (tenant <> '')),
		CHECK (gpus > 0),
		CHECK (state IN ('open', 'observed', 'unobserved_end', 'end_unknown')),
		-- Only an observed interval has an end the kubelet wrote.
		CHECK ((state = 'observed') = (ended_at_unix_nanos IS NOT NULL)),
		CHECK (started_at_unix_nanos > 0),
		CHECK (ended_at_unix_nanos IS NULL OR ended_at_unix_nanos >= started_at_unix_nanos),
		-- An open row was seen running, and an unobserved_end row was open when its pod went.
		CHECK (state NOT IN ('open', 'unobserved_end') OR last_seen_running_unix_nanos IS NOT NULL),
		CHECK (last_seen_running_unix_nanos IS NULL OR last_seen_running_unix_nanos > 0),
		CHECK (start_incomplete IN (0, 1)),
		CHECK (policy_changed IN (0, 1))
	) STRICT`,
	`CREATE INDEX gpu_intervals_started ON gpu_intervals (started_at_unix_nanos)`,
	// The sweep for gone pods reads only open rows, and they are the active set, so a partial index keeps its cost
	// independent of the closed history.
	`CREATE INDEX gpu_intervals_open ON gpu_intervals (uid) WHERE state = 'open'`,
}

// schemaV3 is what version 3 adds.
//
// meter_coverage holds the spans over which complete lists followed each other without a longer pause than the
// meter allows.
// An interval row cannot say this: a quiet hour and an hour the meter was down leave the same rows behind.
// A reader that must not take missing time for zero time needs the difference.
//
// unplaced_pods holds the GPU pods the meter saw and could give no time: a pod that has run and whose
// status lost every start, and one whose finish is before its start.
// Such a pod held devices at some moment between its creation and ended_by, and without this row a complete list
// would vouch for that time while a pod was left out of it.
// ended_by is a moment no earlier than its end, and NULL while the pod is still there.
// A pod that later shows a start while an earlier run is still lost keeps its row, which then ends just before that
// start.
//
// ended_by holds, for a pod first listed as ended without a finish, a moment no earlier than the answer that showed it.
// Nothing else bounds such an end: the largest list gap is a setting, and a later one says nothing about an earlier list.
var schemaV3 = []string{
	`CREATE TABLE ended_by (
		uid                TEXT NOT NULL PRIMARY KEY,
		listed_unix_nanos  INTEGER NOT NULL,
		CHECK (length(uid) > 0),
		CHECK (listed_unix_nanos > 0)
	) STRICT`,
	`CREATE TABLE meter_coverage (
		started_at_unix_nanos INTEGER NOT NULL PRIMARY KEY,
		through_unix_nanos    INTEGER NOT NULL,
		CHECK (started_at_unix_nanos > 0),
		CHECK (through_unix_nanos >= started_at_unix_nanos)
	) STRICT`,
	`CREATE TABLE unplaced_pods (
		uid                    TEXT NOT NULL PRIMARY KEY,
		namespace              TEXT NOT NULL,
		name                   TEXT NOT NULL,
		tenant                 TEXT NOT NULL,
		unattributed           TEXT NOT NULL,
		gpus                   INTEGER NOT NULL,
		reason                 TEXT NOT NULL,
		created_at_unix_nanos  INTEGER NOT NULL,
		first_seen_unix_nanos  INTEGER NOT NULL,
		ended_by_unix_nanos    INTEGER,
		CHECK (length(uid) > 0),
		CHECK (unattributed IN ('', 'no_policy', 'multiple_policies', 'empty_tenant')),
		CHECK ((unattributed = '') = (tenant <> '')),
		CHECK (gpus > 0),
		CHECK (reason IN ('start_lost', 'end_before_start', 'refused')),
		CHECK (first_seen_unix_nanos > 0)
	) STRICT`,
	`CREATE INDEX unplaced_pods_ended_by ON unplaced_pods (ended_by_unix_nanos)`,
}

// Interval is one pod's row in the ledger.
type Interval struct {
	UID       string
	Namespace string
	Name      string
	// Attribution is the one resolved when the row was first written, and it is never rewritten.
	Attribution
	GPUs  int64
	State string
	Start time.Time
	// End is zero unless State is StateObserved.
	End time.Time
	// LastSeenRunning is the start of the latest list that saw the pod not yet terminal, zero if none did.
	// It is the time of a list, not of anything the kubelet wrote: a pod on a node that has lost power can stay
	// Running in the API, so time up to it is an estimate that can overstate.
	LastSeenRunning time.Time
	// StartIncomplete is true when the first list that saw the pod showed that an earlier run's start was lost.
	StartIncomplete bool
	// PolicyChanged is true when a later list resolved the namespace to another tenant or to none.
	// The time stays with the first attribution; splitting it at the change is not done.
	PolicyChanged bool
}

// Store is an open GPU-second ledger.
type Store struct {
	db       *sql.DB
	path     string
	resource corev1.ResourceName
	// maxListGap is the longest pause between two complete lists that still extends a coverage span.
	maxListGap time.Duration
}

// SetMaxListGap sets the longest pause between two complete lists that the ledger still records as unbroken
// listing.
// It must be called before the meter starts, and a value that is not positive is refused.
func (s *Store) SetMaxListGap(d time.Duration) error {
	if d <= 0 {
		return fmt.Errorf("the longest pause between complete lists must be positive, not %s", d)
	}
	s.maxListGap = d
	return nil
}

// fileURI escapes path so that '?', '#' and '%' in a file name are read as part of the name.
// The driver hands a file: name to SQLite as a URI, which would otherwise take them as its query or fragment.
func fileURI(path string) string {
	return "file:" + (&url.URL{Path: path}).EscapedPath()
}

// Open opens the ledger at path for writing, creating it bound to resource when absent.
//
// It refuses a file that is not this meter's ledger, one at another schema version, and one created for another
// resource, because rows of two resources in one ledger would be summed as one.
func Open(path string, resource corev1.ResourceName) (*Store, error) {
	if err := ValidateResource(resource); err != nil {
		return nil, err
	}
	// _txlock=immediate takes the write lock when a transaction begins, so the schema check and the schema creation
	// below are one step, and a second process opening a fresh file waits for the first instead of failing on a
	// table that appeared between its check and its CREATE.
	db, err := sql.Open("sqlite", fileURI(path)+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("open gpu meter ledger %s: %w", path, err)
	}
	// One connection serialises the poller's transactions, which is the only writer there is.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path, resource: resource, maxListGap: DefaultMaxListGap}
	if err := s.initialise(); err != nil {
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
	db, err := sql.Open("sqlite", fileURI(path)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open gpu meter ledger %s read-only: %w", path, err)
	}
	s := &Store{db: db, path: path}
	if s.resource, err = s.verify(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, err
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

// Resource is the resource the ledger was created to meter.
func (s *Store) Resource() corev1.ResourceName { return s.resource }

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func tableExists(ctx context.Context, q queryer, name string) (bool, error) {
	var got string
	err := q.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// verify checks that q is this meter's ledger at this schema version, and returns the resource it meters.
func (s *Store) verify(ctx context.Context, q queryer) (corev1.ResourceName, error) {
	// The version is read first, so that a ledger of an earlier layout is refused by its version, which names the
	// cause, before a missing table would make it look like some other database.
	if ok, err := tableExists(ctx, q, "schema_migrations"); err == nil && ok {
		var have int
		if err := q.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&have); err == nil && have != schemaVersion {
			return "", fmt.Errorf("%s is not a gpu meter ledger of this layout: it is at schema version %d and this binary "+
				"reads version %d; it is either another ledger or a meter ledger of an unreleased earlier layout, and "+
				"neither is migrated",
				s.path, have, schemaVersion)
		}
	}
	for _, table := range []string{"schema_migrations", "meter_meta", "gpu_intervals", "meter_coverage", "unplaced_pods", "ended_by"} {
		ok, err := tableExists(ctx, q, table)
		if err != nil {
			return "", fmt.Errorf("read gpu meter ledger %s schema: %w", s.path, err)
		}
		if !ok {
			return "", fmt.Errorf("%s is not a gpu meter ledger: it has no %s table", s.path, table)
		}
	}
	var kind, resource string
	if err := q.QueryRowContext(ctx, `SELECT value FROM meter_meta WHERE key = 'kind'`).Scan(&kind); err != nil || kind != ledgerKind {
		return "", fmt.Errorf("%s is not a gpu meter ledger: its kind is %q (%v)", s.path, kind, err)
	}
	var have int
	if err := q.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&have); err != nil {
		return "", fmt.Errorf("read gpu meter ledger %s schema version: %w", s.path, err)
	}
	if have != schemaVersion {
		return "", fmt.Errorf("gpu meter ledger %s is at schema version %d and this binary understands %d", s.path, have, schemaVersion)
	}
	if err := q.QueryRowContext(ctx, `SELECT value FROM meter_meta WHERE key = 'resource'`).Scan(&resource); err != nil {
		return "", fmt.Errorf("gpu meter ledger %s names no resource: %w", s.path, err)
	}
	return corev1.ResourceName(resource), nil
}

// initialise creates the schema in an empty file, or verifies the one present, inside one write transaction.
func (s *Store) initialise() error {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin gpu meter ledger %s schema: %w", s.path, err)
	}
	defer func() { _ = tx.Rollback() }()
	exists, err := tableExists(ctx, tx, "schema_migrations")
	if err != nil {
		return fmt.Errorf("read gpu meter ledger %s schema: %w", s.path, err)
	}
	if !exists {
		// A database with no schema_migrations is not therefore empty.
		// Anything else in it belongs to some other program, and the meter's tables must not be written beside it.
		// Every row counts, internal ones included.
		// SQLite writes sqlite_* objects only on behalf of a schema someone created, so a fresh file has none.
		// A LIKE 'sqlite_%' filter would also pass a foreign table such as sqlitecache, since _ matches any character.
		var objects int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master`).Scan(&objects); err != nil {
			return fmt.Errorf("read gpu meter ledger %s schema: %w", s.path, err)
		}
		if objects > 0 {
			return fmt.Errorf("%s is not a gpu meter ledger: it holds %d schema objects of another program", s.path, objects)
		}
	}
	if exists {
		migrated, err := s.migrateV2(ctx, tx)
		if err != nil {
			return err
		}
		have, err := s.verify(ctx, tx)
		if err != nil {
			return err
		}
		if have != s.resource {
			return fmt.Errorf("gpu meter ledger %s meters %s and this meter was given %s; use another ledger for another resource",
				s.path, have, s.resource)
		}
		if migrated {
			return tx.Commit()
		}
		return nil
	}
	for _, stmt := range append(append([]string{}, schema...), schemaV3...) {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("gpu meter ledger %s schema: %w", s.path, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, ?)`, schemaVersion, time.Now().UnixNano()); err != nil {
		return fmt.Errorf("record gpu meter ledger %s schema: %w", s.path, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meter_meta VALUES ('kind', ?), ('resource', ?)`,
		ledgerKind, string(s.resource)); err != nil {
		return fmt.Errorf("record gpu meter ledger %s identity: %w", s.path, err)
	}
	return tx.Commit()
}

// migrateV2 adds version 3's tables to a file that is exactly at version 2, and reports whether it did.
//
// The file keeps its intervals and gains no coverage span, because version 2 never recorded when it was listing.
// Its whole past is therefore time the ledger cannot vouch for, which is true of it.
// A file at any other version is left for verify to refuse.
func (s *Store) migrateV2(ctx context.Context, tx *sql.Tx) (bool, error) {
	var have int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&have); err != nil {
		return false, fmt.Errorf("read gpu meter ledger %s schema version: %w", s.path, err)
	}
	if have != 2 {
		return false, nil
	}
	// Only a meter ledger is migrated: internal/usage and internal/ledger keep the same table at low versions.
	var kind string
	if ok, err := tableExists(ctx, tx, "meter_meta"); err != nil || !ok {
		return false, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meter_meta WHERE key = 'kind'`).Scan(&kind); err != nil || kind != ledgerKind {
		return false, nil
	}
	for _, stmt := range schemaV3 {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return false, fmt.Errorf("migrate gpu meter ledger %s to version 3: %w", s.path, err)
		}
	}
	now := time.Now().UnixNano()
	// Version 2 kept no list for an end that nothing bounds, and that end came before this file was opened.
	// A guess from the start of the pod would leave a pod that ran past midnight out of the new day.
	if _, err := tx.ExecContext(ctx, `INSERT INTO ended_by SELECT uid, ? FROM gpu_intervals
		WHERE state IN ('unobserved_end', 'end_unknown') AND last_seen_running_unix_nanos IS NULL`, now); err != nil {
		return false, fmt.Errorf("bound the unknown ends of gpu meter ledger %s: %w", s.path, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (3, ?)`, now); err != nil {
		return false, fmt.Errorf("record gpu meter ledger %s migration: %w", s.path, err)
	}
	return true, nil
}

// ApplyResult is what one list changed in the ledger.
type ApplyResult struct {
	// Upserted is how many observations were offered to the ledger; a terminal one without a start changes a row
	// only when the ledger already held it, and Closed counts those.
	Upserted int
	// Closed is how many held rows a terminal status without any start turned into end_unknown.
	Closed int
	// Gone is how many open intervals became unobserved_end because their pod was no longer listed.
	Gone int
	// Refused names the pods whose observation a constraint of the ledger refused.
	// Each was left as the ledger held it, and the rest of the list was recorded.
	Refused []string
	// Unplaced is how many pods this list first recorded as seen and impossible to time.
	Unplaced int
}

// metaLastCompleteList is the meter_meta key of the start of the latest list that was recorded in full.
// A reader has no other way to tell a meter that stopped from one that is running, because an open row looks the
// same in both.
const metaLastCompleteList = "last_complete_list_unix_nanos"

// refusedByConstraint reports whether the ledger refused a statement by one of its own constraints.
// The primary result code is the low byte, and SQLITE_CONSTRAINT is 19.
func refusedByConstraint(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == 19
}

// The upserts never rewrite the tenant a row was first written under; markPolicyChanged records a different later
// resolution instead, because moving the row would move time already reported for earlier periods to a tenant that
// did not hold it then.
// start_incomplete is likewise fixed by the first list: a later list cannot recover a start the first one had lost,
// and the MIN below keeps any start an earlier list did see.
// An observed row's state and times are never touched again, because its end came from the kubelet once the pod was
// terminal.
//
// markPolicyChanged runs for every observation, apart from the upserts and whatever state the row is in, so a pod
// that stays listed after it ended still records a later change.
const markPolicyChanged = `UPDATE gpu_intervals SET policy_changed = 1
	WHERE uid = ? AND policy_changed = 0 AND (tenant <> ? OR unattributed <> ?)`

// closeWithoutStart closes a row the meter already holds when a terminal status has lost every start.
// It creates no row, because a pod never seen with a start has no time the meter can place.
const closeWithoutStart = `UPDATE gpu_intervals SET state = 'end_unknown'
	WHERE uid = ? AND state IN ('open', 'unobserved_end')`

// recordUnplaced keeps the first sighting of a pod the meter could give no time.
// A pod the ledger already holds an interval for is not written: its time is on that row, however it ends.
const recordUnplaced = `INSERT INTO unplaced_pods (uid, namespace, name, tenant, unattributed, gpus, reason,
		created_at_unix_nanos, first_seen_unix_nanos)
	SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?
	WHERE NOT EXISTS (SELECT 1 FROM gpu_intervals WHERE uid = ?)
	ON CONFLICT (uid) DO NOTHING`

// endUnplaced bounds the end of an unplaced pod by the first list that showed it ended or did not show it at all.
const endUnplaced = `UPDATE unplaced_pods SET ended_by_unix_nanos = ? WHERE uid = ? AND ended_by_unix_nanos IS NULL`

// boundUnplaced ends the unresolved span of a pod just before the start its interval holds.
// The nanosecond keeps a window that begins at that start free of the record, because the interval covers it whole.
const boundUnplaced = `UPDATE unplaced_pods SET ended_by_unix_nanos = MIN(COALESCE(ended_by_unix_nanos, ?1), ?1) WHERE uid = ?2`

const insertColumns = `INSERT INTO gpu_intervals (uid, namespace, name, tenant, unattributed, gpus, state,
		started_at_unix_nanos, ended_at_unix_nanos, last_seen_running_unix_nanos, start_incomplete, policy_changed)`

const upsertOpen = insertColumns + `
	VALUES (?, ?, ?, ?, ?, ?, 'open', ?, NULL, ?, ?, 0)
	ON CONFLICT (uid) DO UPDATE SET state = 'open',
		started_at_unix_nanos = MIN(started_at_unix_nanos, excluded.started_at_unix_nanos),
		last_seen_running_unix_nanos = MAX(last_seen_running_unix_nanos, excluded.last_seen_running_unix_nanos)
	WHERE state IN ('open', 'unobserved_end')`

const upsertObserved = insertColumns + `
	VALUES (?, ?, ?, ?, ?, ?, 'observed', ?, ?, NULL, ?, 0)
	ON CONFLICT (uid) DO UPDATE SET state = 'observed',
		started_at_unix_nanos = MIN(started_at_unix_nanos, excluded.started_at_unix_nanos),
		ended_at_unix_nanos = excluded.ended_at_unix_nanos
	WHERE state <> 'observed'`

// A terminal pod without end evidence stops accruing: last_seen_running keeps the last list that saw it running.
// It stays open to a later observed upsert, in case the finish times are written after the phase.
const upsertEndUnknown = insertColumns + `
	VALUES (?, ?, ?, ?, ?, ?, 'end_unknown', ?, NULL, NULL, ?, 0)
	ON CONFLICT (uid) DO UPDATE SET state = 'end_unknown',
		started_at_unix_nanos = MIN(started_at_unix_nanos, excluded.started_at_unix_nanos)
	WHERE state IN ('open', 'unobserved_end')`

// place writes what one observation says to its interval, or to the unplaced pods when it has no time to give.
// seen is the start of the list and answeredBy a moment no earlier than the answer that showed the pod.
func place(ctx context.Context, tx *sql.Tx, o *Observation, seen, answeredBy int64, res *ApplyResult) error {
	incomplete := 0
	if o.StartIncomplete {
		incomplete = 1
	}
	var err error
	unplaced := ""
	switch {
	case o.Unplaceable != "":
		unplaced = o.Unplaceable
	case o.Start.IsZero():
		var r sql.Result
		if r, err = tx.ExecContext(ctx, closeWithoutStart, o.UID); err == nil {
			var n int64
			n, err = r.RowsAffected()
			res.Closed += int(n)
		}
		// A status that lost runs it once showed says the pod ran, and nothing says when.
		if o.StartIncomplete {
			unplaced = UnplacedStartLost
		}
	case !o.Terminal:
		_, err = tx.ExecContext(ctx, upsertOpen, o.UID, o.Namespace, o.Name, o.Tenant, o.Unattributed, o.GPUs,
			o.Start.UnixNano(), seen, incomplete)
	case !o.End.IsZero():
		_, err = tx.ExecContext(ctx, upsertObserved, o.UID, o.Namespace, o.Name, o.Tenant, o.Unattributed, o.GPUs,
			o.Start.UnixNano(), o.End.UnixNano(), incomplete)
	default:
		_, err = tx.ExecContext(ctx, upsertEndUnknown, o.UID, o.Namespace, o.Name, o.Tenant, o.Unattributed, o.GPUs,
			o.Start.UnixNano(), incomplete)
		if err == nil {
			// The first such list is the bound, and later ones only repeat it.
			_, err = tx.ExecContext(ctx, `INSERT INTO ended_by VALUES (?, ?) ON CONFLICT (uid) DO NOTHING`, o.UID, answeredBy)
		}
	}
	if err == nil && unplaced == "" && !o.Start.IsZero() {
		err = settleUnplaced(ctx, tx, o)
	}
	if err == nil && unplaced != "" {
		var r sql.Result
		if r, err = tx.ExecContext(ctx, recordUnplaced, o.UID, o.Namespace, o.Name, o.Tenant, o.Unattributed, o.GPUs,
			unplaced, o.Created.UnixNano(), answeredBy, o.UID); err == nil {
			var n int64
			n, err = r.RowsAffected()
			res.Unplaced += int(n)
		}
	}
	// A pod recorded while it waited can end with a status that shows no run at all, and its record still needs its end.
	if err == nil && o.Terminal {
		_, err = tx.ExecContext(ctx, endUnplaced, answeredBy, o.UID)
	}
	return err
}

// settleUnplaced narrows the unplaced record of a pod to the time its interval does not cover.
// The row decides that and not the observation, because a row whose end is known keeps its start whatever a later status shows.
func settleUnplaced(ctx context.Context, tx *sql.Tx, o *Observation) error {
	var start int64
	if err := tx.QueryRowContext(ctx, `SELECT started_at_unix_nanos FROM gpu_intervals WHERE uid = ?`, o.UID).Scan(&start); err != nil {
		return fmt.Errorf("read back the interval of pod %s/%s (%s): %w", o.Namespace, o.Name, o.UID, err)
	}
	if !o.StartIncomplete && start <= o.Start.UnixNano() {
		// Every run is on the row now, and the record would refuse the pod's windows for good beside it.
		_, err := tx.ExecContext(ctx, `DELETE FROM unplaced_pods WHERE uid = ?`, o.UID)
		return err
	}
	// The interval begins at its stored start, and a run is somewhere before it.
	// Without the record a day that ended before this start would read as one without GPU time.
	_, err := tx.ExecContext(ctx, boundUnplaced, start-1, o.UID)
	return err
}

// recordRefused takes back an observation the ledger's constraints refused, and says that the pod was there.
func recordRefused(ctx context.Context, tx *sql.Tx, o *Observation, seen, answeredBy int64, err error, res *ApplyResult) error {
	// ROLLBACK TO leaves the savepoint in place, so it is released with it.
	for _, stmt := range []string{`ROLLBACK TO observation`, `RELEASE observation`} {
		if _, rerr := tx.ExecContext(ctx, stmt); rerr != nil {
			return fmt.Errorf("undo refused pod %s/%s (%s): %w", o.Namespace, o.Name, o.UID, rerr)
		}
	}
	res.Refused = append(res.Refused, fmt.Sprintf("%s/%s (%s): %v", o.Namespace, o.Name, o.UID, err))
	// A pod with no row would otherwise leave nothing behind once it is gone, and a later list within
	// maxListGap would join the coverage across the list that saw it.
	// A pod that has a row keeps it, with its last sighting.
	// A record the ledger refuses as well is left out: the refusal above is all that can be said of it.
	created := seen
	if !o.Created.IsZero() {
		created = o.Created.UnixNano()
	}
	r, uerr := tx.ExecContext(ctx, recordUnplaced, o.UID, o.Namespace, o.Name, o.Tenant, o.Unattributed, o.GPUs,
		UnplacedRefused, created, answeredBy, o.UID)
	switch {
	case uerr == nil:
		n, _ := r.RowsAffected()
		res.Unplaced += int(n)
		if o.Terminal {
			if _, err := tx.ExecContext(ctx, endUnplaced, answeredBy, o.UID); err != nil {
				return fmt.Errorf("bound the end of refused pod %s/%s (%s): %w", o.Namespace, o.Name, o.UID, err)
			}
		}
	case !refusedByConstraint(uerr):
		return fmt.Errorf("record refused pod %s/%s (%s) as unplaced: %w", o.Namespace, o.Name, o.UID, uerr)
	}
	return nil
}

// Apply records one complete list whose answer is no later than its observations say.
// A list that showed no GPU pod says nothing of that, so a meter that has the time uses ApplyAnswered.
func (s *Store) Apply(ctx context.Context, listedAt time.Time, obs []Observation, listed map[string]bool) (ApplyResult, error) {
	answeredAt := listedAt
	for i := range obs {
		if obs[i].AnsweredBy.After(answeredAt) {
			answeredAt = obs[i].AnsweredBy
		}
	}
	return s.ApplyAnswered(ctx, listedAt, answeredAt, obs, listed)
}

// goneFrom reads the pods a query names and returns those a list did not show.
func goneFrom(ctx context.Context, tx *sql.Tx, query string, listed map[string]bool) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	var gone []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !listed[uid] {
			gone = append(gone, uid)
		}
	}
	return gone, closeRows(rows)
}

// ApplyAnswered records one complete list in a single transaction.
//
// answeredAt must be taken after the last page was answered, so a pod the list did not show was gone by then.
// listedAt must be taken before the list was requested, so that it is no later than the moment the apiserver
// answered.
// listed holds the UID of every pod the list returned, observed or not.
// An open interval whose UID is absent from it becomes unobserved_end; a listed pod that produced no observation
// keeps its row, because it has not gone.
func (s *Store) ApplyAnswered(ctx context.Context, listedAt, answeredAt time.Time, obs []Observation, listed map[string]bool) (ApplyResult, error) {
	var res ApplyResult
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, fmt.Errorf("begin gpu meter apply: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	seen := listedAt.UnixNano()
	for _, o := range obs {
		// One observation the ledger's constraints refuse must not undo the others: the whole list is one
		// transaction, and a single such pod would otherwise stop every tenant's metering for as long as it existed.
		if _, err := tx.ExecContext(ctx, `SAVEPOINT observation`); err != nil {
			return res, fmt.Errorf("begin recording pod %s/%s (%s): %w", o.Namespace, o.Name, o.UID, err)
		}
		// A list that starts before midnight can show a pod that ended after it.
		// The start of the list would then leave the pod out of the new day.
		answeredBy := seen
		if o.AnsweredBy.After(listedAt) {
			answeredBy = o.AnsweredBy.UnixNano()
		}
		err := place(ctx, tx, &o, seen, answeredBy, &res)
		if refusedByConstraint(err) {
			if err := recordRefused(ctx, tx, &o, seen, answeredBy, err, &res); err != nil {
				return res, err
			}
			continue
		}
		if err != nil {
			return res, fmt.Errorf("record pod %s/%s (%s): %w", o.Namespace, o.Name, o.UID, err)
		}
		if _, err := tx.ExecContext(ctx, markPolicyChanged, o.UID, o.Tenant, o.Unattributed); err != nil {
			return res, fmt.Errorf("record policy change of pod %s/%s (%s): %w", o.Namespace, o.Name, o.UID, err)
		}
		if _, err := tx.ExecContext(ctx, `RELEASE observation`); err != nil {
			return res, fmt.Errorf("finish recording pod %s/%s (%s): %w", o.Namespace, o.Name, o.UID, err)
		}
		if o.Unplaceable == "" {
			res.Upserted++
		}
	}

	gone, err := goneFrom(ctx, tx, `SELECT uid FROM gpu_intervals WHERE state = 'open'`, listed)
	if err != nil {
		return res, fmt.Errorf("read open gpu intervals: %w", err)
	}
	for _, uid := range gone {
		if _, err := tx.ExecContext(ctx, `UPDATE gpu_intervals SET state = 'unobserved_end'
			WHERE uid = ? AND state = 'open'`, uid); err != nil {
			return res, fmt.Errorf("close gone gpu interval %s: %w", uid, err)
		}
		res.Gone++
	}
	gone, err = goneFrom(ctx, tx, `SELECT uid FROM unplaced_pods WHERE ended_by_unix_nanos IS NULL`, listed)
	if err != nil {
		return res, fmt.Errorf("read unplaced pods: %w", err)
	}
	for _, uid := range gone {
		if _, err := tx.ExecContext(ctx, endUnplaced, answeredAt.UnixNano(), uid); err != nil {
			return res, fmt.Errorf("bound the end of unplaced pod %s: %w", uid, err)
		}
	}
	// Written with the rows it describes, so it never names a list whose rows were rolled back.
	// A list with a refused row is not complete: that pod's row keeps its earlier sighting, and a fresh time here
	// would vouch for it.
	if len(res.Refused) > 0 {
		if err := tx.Commit(); err != nil {
			return res, fmt.Errorf("commit gpu meter apply: %w", err)
		}
		return res, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meter_meta VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, metaLastCompleteList, strconv.FormatInt(seen, 10)); err != nil {
		return res, fmt.Errorf("record the time of this list: %w", err)
	}
	if err := s.extendCoverage(ctx, tx, seen); err != nil {
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("commit gpu meter apply: %w", err)
	}
	return res, nil
}

// extendCoverage records that a complete list was taken at seen.
//
// It runs in the list's own transaction and only for a list recorded in full, so a span never reaches past rows
// that were rolled back or refused.
// The latest span grows when the list came within maxListGap of its end, and a new span starts otherwise, which
// leaves the pause between them outside every span.
// A list no later than the span's end changes nothing: a clock that stepped back vouches for no new time.
func (s *Store) extendCoverage(ctx context.Context, tx *sql.Tx, seen int64) error {
	var started, through int64
	err := tx.QueryRowContext(ctx, `SELECT started_at_unix_nanos, through_unix_nanos FROM meter_coverage
		ORDER BY started_at_unix_nanos DESC LIMIT 1`).Scan(&started, &through)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT INTO meter_coverage VALUES (?, ?)`, seen, seen)
	case err != nil:
	case seen <= through:
	case seen-through > int64(s.maxListGap):
		_, err = tx.ExecContext(ctx, `INSERT INTO meter_coverage VALUES (?, ?)`, seen, seen)
	default:
		_, err = tx.ExecContext(ctx, `UPDATE meter_coverage SET through_unix_nanos = ? WHERE started_at_unix_nanos = ?`, seen, started)
	}
	if err != nil {
		return fmt.Errorf("record the coverage of this list: %w", err)
	}
	return nil
}

// LastCompleteList is the start of the latest list the meter recorded in full, and false when the ledger names none.
// A ledger written before this was recorded names none, which is not the same as a meter that never listed.
func (s *Store) LastCompleteList(ctx context.Context) (time.Time, bool, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meter_meta WHERE key = ?`, metaLastCompleteList).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read the last list time from %s: %w", s.path, err)
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("the last list time in %s is %q: %w", s.path, v, err)
	}
	return time.Unix(0, n).UTC(), true, nil
}

// The ledger keeps times as int64 nanoseconds since the epoch, which spans the years 1677 to 2262.
var (
	minNanosTime = time.Unix(0, math.MinInt64)
	maxNanosTime = time.Unix(0, math.MaxInt64)
)

// ErrUnrepresentable is a period bound outside what the ledger's timestamps can express.
// time.UnixNano wraps such a bound silently, which would turn an all-time query into one that matches nothing.
var ErrUnrepresentable = errors.New("the time is outside the years 1677 to 2262 that the ledger can represent")

func checkRepresentable(t time.Time) error {
	if t.Before(minNanosTime) || t.After(maxNanosTime) {
		return fmt.Errorf("%s: %w", t.Format(time.RFC3339), ErrUnrepresentable)
	}
	return nil
}

// Intervals returns the intervals that can contribute to [from, to), optionally for one tenant, ordered by UID so
// that a report over them is the same for the same rows.
// An empty tenant means every tenant and the unattributed rows.
// The selection is the one Summarize applies, made in the query so that history outside the period and other
// tenants' rows are never loaded.
func (s *Store) Intervals(ctx context.Context, from, to time.Time, tenant string) ([]Interval, error) {
	return s.intervals(ctx, s.db, from, to, tenant, -1, false)
}

type rowQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// intervals is Intervals over q, which may be a transaction, returning at most limit rows; a negative limit is none.
//
// withUnbounded adds the rows whose end nothing bounds: no finish and no list that saw the pod running.
// Such a row that started before the period is otherwise left out, although the pod may have held its GPUs into it.
// It is added when the list that first saw the pod ended was taken after the period began.
// A row of a ledger that did not keep that list yet is added when it started within maxListGap before the period.
func (s *Store) intervals(ctx context.Context, q rowQueryer, from, to time.Time, tenant string, limit int,
	withUnbounded bool) ([]Interval, error) {
	if err := checkRepresentable(from); err != nil {
		return nil, err
	}
	if err := checkRepresentable(to); err != nil {
		return nil, err
	}
	f, t := from.UnixNano(), to.UnixNano()
	rows, err := q.QueryContext(ctx, `SELECT uid, namespace, name, tenant, unattributed, gpus, state,
		started_at_unix_nanos, ended_at_unix_nanos, last_seen_running_unix_nanos, start_incomplete, policy_changed
		FROM gpu_intervals
		WHERE started_at_unix_nanos < ?
		AND (started_at_unix_nanos >= ? OR state = 'open'
			OR (state = 'observed' AND ended_at_unix_nanos > ?)
			OR (state IN ('unobserved_end', 'end_unknown') AND last_seen_running_unix_nanos > ?)
			OR (? AND state IN ('unobserved_end', 'end_unknown') AND last_seen_running_unix_nanos IS NULL
				AND NOT EXISTS (SELECT 1 FROM ended_by WHERE ended_by.uid = gpu_intervals.uid AND listed_unix_nanos <= ?)))
		AND (? = '' OR tenant = ?)
		ORDER BY uid LIMIT ?`, t, f, f, f, withUnbounded, f, tenant, tenant, limit)
	if err != nil {
		return nil, fmt.Errorf("read gpu intervals from %s: %w", s.path, err)
	}
	defer func() { _ = rows.Close() }()
	var out []Interval
	for rows.Next() {
		var iv Interval
		var start int64
		var end, seen sql.NullInt64
		if err := rows.Scan(&iv.UID, &iv.Namespace, &iv.Name, &iv.Tenant, &iv.Unattributed, &iv.GPUs, &iv.State,
			&start, &end, &seen, &iv.StartIncomplete, &iv.PolicyChanged); err != nil {
			return nil, fmt.Errorf("read gpu interval from %s: %w", s.path, err)
		}
		iv.Start = time.Unix(0, start).UTC()
		if end.Valid {
			iv.End = time.Unix(0, end.Int64).UTC()
		}
		if seen.Valid {
			iv.LastSeenRunning = time.Unix(0, seen.Int64).UTC()
		}
		out = append(out, iv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read gpu intervals from %s: %w", s.path, err)
	}
	return out, nil
}
