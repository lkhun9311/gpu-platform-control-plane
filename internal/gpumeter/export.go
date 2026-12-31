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
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// The export lets a service that rates GPU time read one tenant's rows for one window without opening the file.
//
// It answers with the coverage spans beside the rows, because the rows alone cannot tell a window in which nothing
// ran from one the meter did not watch.
// Everything in one answer is read in one snapshot, so a span never vouches for a list whose rows the answer lacks.

// MaxExportIntervals bounds the rows of one answer.
// A window with more is refused, because a cut page would read as a tenant that held less.
const MaxExportIntervals = 20000

// exportTimeout bounds one read, so a slow reader cannot hold the ledger's one connection from the poller for long.
const exportTimeout = 10 * time.Second

// ExportedSpan is a stretch of time over which complete lists followed each other closely enough to count as
// unbroken listing.
// Both ends are times of lists, and both are inside the span.
type ExportedSpan struct {
	From    string `json:"from"`
	Through string `json:"through"`
}

// ExportedInterval is one pod's row.
// The times are RFC 3339 with nanoseconds, so a reader computes the same GPU-nanoseconds the ledger holds.
type ExportedInterval struct {
	UID       string `json:"uid"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	GPUs      int64  `json:"gpus"`
	State     string `json:"state"`
	StartedAt string `json:"startedAt"`
	// EndedAt is present only on an observed row.
	EndedAt *string `json:"endedAt,omitempty"`
	// LastSeenRunning is absent on a row no list saw running.
	LastSeenRunning *string `json:"lastSeenRunning,omitempty"`
	StartIncomplete bool    `json:"startIncomplete"`
	PolicyChanged   bool    `json:"policyChanged"`
}

// ExportedUnplaced is a pod the meter saw and could give no time.
// It held devices at some moment since CreatedAt, and the ledger does not know when or for how long.
// It can stand beside an interval of the same pod, which then begins after the run that was lost.
type ExportedUnplaced struct {
	UID         string `json:"uid"`
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
	GPUs        int64  `json:"gpus"`
	Reason      string `json:"reason"`
	CreatedAt   string `json:"createdAt"`
	FirstSeenAt string `json:"firstSeenAt"`
}

// ExportPage is what the export answers.
// Tenant, From and To repeat the request, so a reader can refuse an answer to some other question.
type ExportPage struct {
	// Resource is the extended resource the ledger meters, which is the only GPU class it can name.
	Resource string `json:"resource"`
	Tenant   string `json:"tenant"`
	From     string `json:"from"`
	To       string `json:"to"`
	// Coverage holds every span that meets [From, To), oldest first.
	Coverage  []ExportedSpan     `json:"coverage"`
	Intervals []ExportedInterval `json:"intervals"`
	Unplaced  []ExportedUnplaced `json:"unplaced"`
}

// ErrTooManyIntervals is a window with more rows than one answer may carry.
var ErrTooManyIntervals = errors.New("the window holds more intervals than one export answer may carry")

func stamp(nanos int64) string { return time.Unix(0, nanos).UTC().Format(time.RFC3339Nano) }

// Export reads one tenant's rows that can contribute to [from, to), with the coverage and the unplaced pods that
// meet it.
// An empty tenant is refused: in Intervals it means every tenant, which no caller of the export may read as one.
func (s *Store) Export(ctx context.Context, tenant string, from, to time.Time) (ExportPage, error) {
	page := ExportPage{Resource: string(s.resource), Tenant: tenant, From: stamp(from.UnixNano()), To: stamp(to.UnixNano()),
		Coverage: []ExportedSpan{}, Intervals: []ExportedInterval{}, Unplaced: []ExportedUnplaced{}}
	if tenant == "" {
		return page, errors.New("the export needs a tenant")
	}
	if err := checkRepresentable(from); err != nil {
		return page, err
	}
	if err := checkRepresentable(to); err != nil {
		return page, err
	}
	if !from.Before(to) {
		return page, fmt.Errorf("the window [%s, %s) is empty", page.From, page.To)
	}
	f, t := from.UnixNano(), to.UnixNano()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, fmt.Errorf("begin gpu meter export: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	spans, err := tx.QueryContext(ctx, `SELECT started_at_unix_nanos, through_unix_nanos FROM meter_coverage
		WHERE started_at_unix_nanos < ? AND through_unix_nanos >= ? ORDER BY started_at_unix_nanos`, t, f)
	if err != nil {
		return page, fmt.Errorf("read gpu meter coverage from %s: %w", s.path, err)
	}
	for spans.Next() {
		var a, b int64
		if err := spans.Scan(&a, &b); err != nil {
			_ = spans.Close()
			return page, fmt.Errorf("read gpu meter coverage from %s: %w", s.path, err)
		}
		page.Coverage = append(page.Coverage, ExportedSpan{From: stamp(a), Through: stamp(b)})
	}
	if err := closeRows(spans); err != nil {
		return page, fmt.Errorf("read gpu meter coverage from %s: %w", s.path, err)
	}

	ivs, err := s.intervals(ctx, tx, from, to, tenant, MaxExportIntervals+1, true)
	if err != nil {
		return page, err
	}
	if len(ivs) > MaxExportIntervals {
		return page, fmt.Errorf("tenant %q in [%s, %s): %w (%d)", tenant, page.From, page.To, ErrTooManyIntervals, MaxExportIntervals)
	}
	for _, iv := range ivs {
		e := ExportedInterval{UID: iv.UID, Namespace: iv.Namespace, Name: iv.Name, GPUs: iv.GPUs, State: iv.State,
			StartedAt: stamp(iv.Start.UnixNano()), StartIncomplete: iv.StartIncomplete, PolicyChanged: iv.PolicyChanged}
		if !iv.End.IsZero() {
			v := stamp(iv.End.UnixNano())
			e.EndedAt = &v
		}
		if !iv.LastSeenRunning.IsZero() {
			v := stamp(iv.LastSeenRunning.UnixNano())
			e.LastSeenRunning = &v
		}
		page.Intervals = append(page.Intervals, e)
	}

	// A pod with no time held its devices somewhere between its creation and its end, so it meets the window when that
	// span does, and a pod that is still there has no end yet.
	un, err := tx.QueryContext(ctx, `SELECT uid, namespace, name, gpus, reason, created_at_unix_nanos, first_seen_unix_nanos
		FROM unplaced_pods WHERE tenant = ? AND created_at_unix_nanos < ? AND (ended_by_unix_nanos IS NULL OR ended_by_unix_nanos >= ?)
		ORDER BY uid LIMIT ?`, tenant, t, f, MaxExportIntervals+1)
	if err != nil {
		return page, fmt.Errorf("read unplaced pods from %s: %w", s.path, err)
	}
	for un.Next() {
		var u ExportedUnplaced
		var created, seen int64
		if err := un.Scan(&u.UID, &u.Namespace, &u.Name, &u.GPUs, &u.Reason, &created, &seen); err != nil {
			_ = un.Close()
			return page, fmt.Errorf("read unplaced pods from %s: %w", s.path, err)
		}
		u.CreatedAt, u.FirstSeenAt = stamp(created), stamp(seen)
		page.Unplaced = append(page.Unplaced, u)
	}
	if err := closeRows(un); err != nil {
		return page, fmt.Errorf("read unplaced pods from %s: %w", s.path, err)
	}
	if len(page.Unplaced) > MaxExportIntervals {
		return page, fmt.Errorf("tenant %q in [%s, %s): unplaced pods: %w (%d)", tenant, page.From, page.To, ErrTooManyIntervals, MaxExportIntervals)
	}
	return page, nil
}

func closeRows(rows *sql.Rows) error {
	if err := rows.Close(); err != nil {
		return err
	}
	return rows.Err()
}

// ExportHandler serves GET ?tenant=T&from=RFC3339&to=RFC3339.
// Every parameter is required and none is defaulted, because an answer for a window or a tenant nobody named would
// be rated as if it had been asked for.
func ExportHandler(s *Store) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		tenant := q.Get("tenant")
		if tenant == "" {
			http.Error(w, "tenant is required", http.StatusBadRequest)
			return
		}
		from, err := time.Parse(time.RFC3339Nano, q.Get("from"))
		if err != nil {
			http.Error(w, "from must be an RFC 3339 time", http.StatusBadRequest)
			return
		}
		to, err := time.Parse(time.RFC3339Nano, q.Get("to"))
		if err != nil {
			http.Error(w, "to must be an RFC 3339 time", http.StatusBadRequest)
			return
		}
		if !from.Before(to) {
			http.Error(w, "from must be before to", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), exportTimeout)
		defer cancel()
		page, err := s.Export(ctx, tenant, from, to)
		switch {
		case errors.Is(err, ErrTooManyIntervals), errors.Is(err, ErrUnrepresentable):
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		case err != nil:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
	})
}

// RequireBearerTokenFile wraps next so that it answers only a caller that sends the token held in path.
//
// It refuses a missing or empty file, because an export that silently served without a token would hand every
// tenant's pods to anyone who can reach the port.
// Trailing newlines are trimmed, since a Secret written from a file usually ends with one.
// The token is read once; a rotated token needs a restart.
func RequireBearerTokenFile(path string, next http.Handler) (http.Handler, error) {
	if path == "" {
		return nil, errors.New("the gpu meter export needs a bearer token file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("gpu meter export token file: %w", err)
	}
	token := strings.TrimRight(string(raw), "\r\n")
	if token == "" {
		return nil, fmt.Errorf("gpu meter export token file %s is empty; refusing to serve the export open", path)
	}
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		// Digests are compared, so the comparison takes the same time whatever the length of what was sent.
		sum := sha256.Sum256([]byte(got))
		if !ok || subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="gpu-meter"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	}), nil
}

// ExportServer serves the export for as long as the manager runs.
type ExportServer struct {
	Addr    string
	Handler http.Handler
}

// ExportPath is where the export is served.
const ExportPath = "/gpu-meter/intervals"

// NeedLeaderElection keeps the export on the replica that writes the ledger.
// Another replica's file holds no lists, and an answer from it would be an empty ledger with no coverage.
func (e *ExportServer) NeedLeaderElection() bool { return true }

// Start listens until ctx ends.
func (e *ExportServer) Start(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.Handle(ExportPath, e.Handler)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      exportTimeout + 5*time.Second,
		IdleTimeout:       time.Minute,
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", e.Addr)
	if err != nil {
		return fmt.Errorf("listen for the gpu meter export on %s: %w", e.Addr, err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return fmt.Errorf("gpu meter export: %w", err)
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
		return nil
	}
}
