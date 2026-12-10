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
	"net/url"
	"os"
	"path/filepath"
)

// OpenForRead opens an existing usage ledger without writing to it.
//
// Open is the gateway's: it creates the schema in a file that lacks it and mints an identity in one that has none.
// A reader that did either would turn a zero-byte or unrelated file into an empty ledger and report that it held no
// usage, so this one opens the file read-only and refuses anything a gateway did not leave behind.
func OpenForRead(path string) (*Store, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("usage ledger %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("usage ledger %s is not a regular file", path)
	}
	dsn, err := readOnlyDSN(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open usage ledger %s read-only: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path}
	if err := s.checkReadable(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// readOnlyDSN builds the SQLite URI for path.
//
// The path is escaped as a URI path, because SQLite reads the name as a URI: an unescaped "?" would start the query
// early and open another file, "#" would drop every option after it, mode=ro included, and "%" would be decoded.
//
// A file with no -wal beside it is opened immutable.
// No writer has it open, since a connection in WAL mode keeps the -wal file while it is open, so nothing is waiting
// uncheckpointed, and immutable is what keeps SQLite from creating -wal and -shm beside a closed WAL-mode file, which
// it does even in mode=ro and which fails on a read-only mount.
// A file with a -wal is read in plain mode=ro, so the rows in the log are seen; that needs a writable directory for
// the -shm, as any reader of a live WAL database does.
// A writer that opens the file after the check, while this read runs, is not supported: an immutable reader assumes
// the file does not change, so copy or quiesce a ledger before reading it this way.
func readOnlyDSN(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("usage ledger %s: %w", path, err)
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout(5000)")
	if _, err := os.Lstat(abs + "-wal"); errors.Is(err, os.ErrNotExist) {
		q.Set("immutable", "1")
	} else if err != nil {
		return "", fmt.Errorf("usage ledger %s write-ahead log: %w", path, err)
	}
	return (&url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}).String(), nil
}

// checkReadable refuses a file that is not a usage ledger at this binary's schema version, and reads its identity.
func (s *Store) checkReadable() error {
	for _, table := range []string{"schema_migrations", "usage_records", "ledger_identity"} {
		var name string
		err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%s has no %s table, so it is not a usage ledger a gateway has opened", s.path, table)
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", s.path, err)
		}
	}
	var have sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&have); err != nil {
		return fmt.Errorf("read usage ledger %s schema version: %w", s.path, err)
	}
	if !have.Valid || have.Int64 != schemaVersion {
		return fmt.Errorf("usage ledger %s is at schema version %v and this binary reads %d", s.path, have.Int64,
			schemaVersion)
	}
	// Exactly one identity, because a reader keys its view of the file by it and two would make that view ambiguous.
	rows, err := s.db.Query(`SELECT id FROM ledger_identity`)
	if err != nil {
		return fmt.Errorf("read usage ledger %s identity: %w", s.path, err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("read usage ledger %s identity: %w", s.path, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read usage ledger %s identity: %w", s.path, err)
	}
	if len(ids) != 1 || ids[0] == "" {
		return fmt.Errorf("usage ledger %s has %d identities, want exactly one", s.path, len(ids))
	}
	s.id = ids[0]
	return nil
}
