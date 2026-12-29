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

package console

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

const (
	logStoreName = "the log store"
	logQueryPath = "/select/logsql/query"

	usualLines = 200
	maxLines   = 500
	maxSearch  = 200
	// maxRequestID is more than any ID the ledger keeps whole; a longer one is refused and not looked up.
	maxRequestID = 1024
	// maxBuckets is how many bars the histogram has at most.
	maxBuckets = 120

	componentField = "service"
)

var (
	// storedHash is an ID the gateway kept only as its hash.
	storedHash = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// entryID is the gateway's own form of one, which has no dot and no slash, because billing is asked for it in a path.
	entryID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

	bucketSizes = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 3 * time.Hour}

	// shownFields are the stored fields a line is shown with, beside those that have a place of their own.
	// They are named here and not copied whole, so a field the collector starts to store stays out until somebody decides about it.
	shownFields = []string{"level", "pod", "namespace", gateway.LogTraceID, "status", "forwarded", "cut_short", "reason", "model", "backend",
		"duration_ms", "error", "code", gateway.LogLeftOut, "fact", "window", "log_count"}
)

// storedLine is one line of the store, which returns every field as a string.
type storedLine map[string]string

// quoted is a value as a LogsQL string, whose rules are those of a Go string.
// Every value a person sends goes into a query through it.
func quoted(v string) string { return strconv.Quote(v) }

func timeFilter(from, to time.Time) string {
	return fmt.Sprintf("_time:[%s, %s)", from.Format(time.RFC3339Nano), to.Format(time.RFC3339Nano))
}

// storeLines asks for lines and returns them, and whether the answer was too large to be read to its end.
func (s *Server) storeLines(ctx context.Context, query string, limit int) (lines []storedLine, cut bool, err error) {
	body, cut, err := s.readSource(ctx, s.cfg.Evidence.Logs, logQueryPath, url.Values{"query": {query}, "limit": {strconv.Itoa(limit)}})
	if err != nil {
		return nil, false, err
	}
	if cut {
		// What is left of the last line is no line.
		body = body[:bytes.LastIndexByte(body, '\n')+1]
		if len(body) == 0 {
			return nil, false, errTooLarge
		}
	}
	for raw := range bytes.Lines(body) {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var l storedLine
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, false, err
		}
		lines = append(lines, l)
	}
	return lines, cut, nil
}

type logBucket struct {
	At       time.Time `json:"at"`
	Lines    int       `json:"lines"`
	CutShort int       `json:"cutShort"`
}

type shownLine struct {
	At        time.Time         `json:"at"`
	Component string            `json:"component"`
	Message   string            `json:"message"`
	RequestID string            `json:"requestId,omitempty"`
	Tenant    string            `json:"tenant,omitempty"`
	EntryID   string            `json:"entryId,omitempty"`
	Fields    map[string]string `json:"fields"`
}

type logsAnswer struct {
	Source        opsSource   `json:"source"`
	Truncated     bool        `json:"truncated"`
	BucketSeconds int64       `json:"bucketSeconds"`
	Buckets       []logBucket `json:"buckets"`
	Lines         []shownLine `json:"lines"`
}

// logFilter turns the filters a page sent into the query's part for them.
func logFilter(q url.Values) (string, *fault) {
	var parts []string
	if v := q.Get("component"); v != "" {
		// A container's name follows the same rule as a tenant's.
		if !tenantName.MatchString(v) {
			return "", badRequest("component is not the name of one")
		}
		parts = append(parts, componentField+":="+quoted(v))
	}
	if v := q.Get("tenant"); v != "" {
		if !tenantName.MatchString(v) {
			return "", badRequest("tenant is not the name of one")
		}
		parts = append(parts, gateway.LogTenant+":="+quoted(v))
	}
	if v := q.Get("requestId"); v != "" {
		if len(v) > maxRequestID {
			return "", badRequest("requestId is too long")
		}
		is := gateway.LogRequestID + ":=" + quoted(gateway.StoredRequestID(v))
		if storedHash.MatchString(v) {
			// Copied from a line it is the stored form, and sent by a client it was hashed again.
			is = "(" + is + " or " + gateway.LogRequestID + ":=" + quoted(v) + ")"
		}
		parts = append(parts, is)
	}
	if v := q.Get("q"); v != "" {
		if !utf8.ValidString(v) || utf8.RuneCountInString(v) > maxSearch || strings.ContainsFunc(v, unicode.IsControl) {
			return "", badRequest(fmt.Sprintf("q must be at most %d printable characters", maxSearch))
		}
		// Quoted twice: as a text inside a regular expression, and that as a string of the query.
		text := quoted("(?i)" + regexp.QuoteMeta(v))
		parts = append(parts, "(_msg:~"+text+" or error:~"+text+")")
	}
	return strings.Join(parts, " "), nil
}

func (s *Server) logs(ctx context.Context, _ session, r *http.Request) (any, *fault) {
	q, refused := opsParams(r, "from", "to", "component", "requestId", "tenant", "q", "limit")
	if refused != nil {
		return nil, refused
	}
	from, to, refused := s.opsRange(q)
	if refused != nil {
		return nil, refused
	}
	limit, refused := opsLimit(q, usualLines, maxLines)
	if refused != nil {
		return nil, refused
	}
	filter, refused := logFilter(q)
	if refused != nil {
		return nil, refused
	}
	query := strings.TrimSpace(timeFilter(from, to) + " " + filter)
	size := bucketFor(from, to)
	out := logsAnswer{Source: answered(""), BucketSeconds: int64(size / time.Second), Buckets: []logBucket{}, Lines: []shownLine{}}
	// One more than asked for says whether older lines were left out.
	lines, cut, err := s.storeLines(ctx, fmt.Sprintf("%s | sort by (_time) desc limit %d", query, limit+1), limit+1)
	if err == nil {
		out.Buckets, err = s.logBuckets(ctx, query, size)
	}
	if err != nil {
		// The lines are not shown without their counts, because one state speaks for both.
		out.Source, out.Buckets = missing(logStoreName, err), []logBucket{}
		return out, nil
	}
	out.Truncated = cut || len(lines) > limit
	for _, l := range lines[:min(len(lines), limit)] {
		at, err := time.Parse(time.RFC3339Nano, l["_time"])
		if err != nil {
			return logsAnswer{Source: missing(logStoreName, err), BucketSeconds: out.BucketSeconds, Buckets: []logBucket{}, Lines: []shownLine{}}, nil
		}
		shown := shownLine{At: at, Component: l[componentField], Message: l["_msg"], RequestID: l[gateway.LogRequestID],
			Tenant: l[gateway.LogTenant], EntryID: l[gateway.LogEntryID], Fields: map[string]string{}}
		for _, f := range shownFields {
			if l[f] != "" {
				shown.Fields[f] = l[f]
			}
		}
		out.Lines = append(out.Lines, shown)
	}
	if len(lines) == 0 {
		out.Source = answered("the log store answered and holds no such line; it keeps lines for a few days, so an older one can be gone")
	}
	return out, nil
}

// bucketFor is the shortest span of time that needs no more than maxBuckets of them.
func bucketFor(from, to time.Time) time.Duration {
	for _, b := range bucketSizes {
		if to.Sub(from) <= maxBuckets*b {
			return b
		}
	}
	return bucketSizes[len(bucketSizes)-1]
}

// logBuckets counts the lines of each span of time, in the store, so the counts do not end where the list does.
func (s *Server) logBuckets(ctx context.Context, query string, size time.Duration) ([]logBucket, error) {
	return storeBuckets(ctx, s, query, size, "count() as lines, count() if (cut_short:*) as cut", func(at time.Time, count func(string) int) logBucket {
		return logBucket{at, count("lines"), count("cut")}
	})
}

// requestBuckets counts the requests of each span of time by how they ended.
// A line that a restarted collector stored twice counts once, as it is listed once.
func (s *Server) requestBuckets(ctx context.Context, query string, size time.Duration) ([]requestBucket, error) {
	stats := make([]string, 0, len(outcomeFilters))
	for _, outcome := range slices.Sorted(maps.Keys(outcomeFilters)) {
		stats = append(stats, fmt.Sprintf("count_uniq(%s) if (%s) as %s", gateway.LogEntryID, outcomeFilters[outcome], outcome))
	}
	return storeBuckets(ctx, s, query, size, strings.Join(stats, ", "), func(at time.Time, count func(string) int) requestBucket {
		return requestBucket{at, count(outcomeCut), count(outcomeRefused), count(outcomeFailed), count(outcomeEnded)}
	})
}

// storeBuckets asks for counts of each span of time, oldest first.
// A count the store did not answer is an error and not zero.
func storeBuckets[T any](ctx context.Context, s *Server, query string, size time.Duration, stats string, made func(time.Time, func(string) int) T) ([]T, error) {
	rows, cut, err := s.storeLines(ctx, fmt.Sprintf("%s | stats by (_time:%ds) %s", query, int64(size/time.Second), stats), maxBuckets+2)
	if err != nil {
		return nil, err
	}
	if cut {
		return nil, errTooLarge
	}
	slices.SortFunc(rows, func(a, b storedLine) int { return cmp.Compare(a["_time"], b["_time"]) })
	out := make([]T, 0, len(rows))
	for _, row := range rows {
		at, broken := time.Parse(time.RFC3339Nano, row["_time"])
		out = append(out, made(at, func(name string) int {
			n, err := strconv.Atoi(row[name])
			broken = errors.Join(broken, err)
			return n
		}))
		if broken != nil {
			return nil, broken
		}
	}
	return out, nil
}

// The ways a listed request ended, by the gateway's last line of it.
const (
	outcomeCut     = "cut"
	outcomeRefused = "refused"
	outcomeFailed  = "failed"
	// outcomeEnded is not "completed", because an engine's error can follow a 200 and only the ledger knows it.
	outcomeEnded = "ended"
)

// outcomeFilters ask the store for one outcome; endedAs says the same of one line, and a test holds the two together.
var outcomeFilters = map[string]string{
	outcomeCut:     `cut_short:*`,
	outcomeRefused: `-cut_short:* forwarded:="false" status:>0`,
	outcomeFailed:  `-cut_short:* (status:="" or status:="0" or -forwarded:="false" status:>=400)`,
	outcomeEnded:   `-cut_short:* -forwarded:="false" status:>0 status:<400`,
}

func endedAs(l storedLine) string {
	status, _ := strconv.Atoi(l["status"])
	switch {
	case l["cut_short"] != "":
		return outcomeCut
	case status == 0:
		return outcomeFailed
	case l["forwarded"] == "false":
		return outcomeRefused
	case status >= http.StatusBadRequest:
		return outcomeFailed
	default:
		return outcomeEnded
	}
}

type listedRequest struct {
	RequestID string `json:"requestId"`
	// Hashed says that only the hash of the client's ID is stored, so no report can be asked for by it.
	Hashed     bool       `json:"hashed"`
	EntryID    string     `json:"entryId"`
	Tenant     string     `json:"tenant"`
	Model      string     `json:"model"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	EndedAt    time.Time  `json:"endedAt"`
	DurationMS *int64     `json:"durationMs"`
	Outcome    string     `json:"outcome"`
	Cause      string     `json:"cause,omitempty"`
	Status     int        `json:"status"`
}

// requestBucket counts one span of time, whatever outcome the list was asked for.
type requestBucket struct {
	At      time.Time `json:"at"`
	Cut     int       `json:"cut"`
	Refused int       `json:"refused"`
	Failed  int       `json:"failed"`
	Ended   int       `json:"ended"`
}

type requestsAnswer struct {
	Source        opsSource       `json:"source"`
	Truncated     bool            `json:"truncated"`
	BucketSeconds int64           `json:"bucketSeconds"`
	Buckets       []requestBucket `json:"buckets"`
	Requests      []listedRequest `json:"requests"`
}

func (s *Server) requests(ctx context.Context, _ session, r *http.Request) (any, *fault) {
	q, refused := opsParams(r, "from", "to", "outcome", "limit")
	if refused != nil {
		return nil, refused
	}
	from, to, refused := s.opsRange(q)
	if refused != nil {
		return nil, refused
	}
	limit, refused := opsLimit(q, usualLines, maxLines)
	if refused != nil {
		return nil, refused
	}
	// Only the gateway in its own namespace may say how a request ended, as in the request's report.
	query := fmt.Sprintf("%s _msg:=%s %s:=%s namespace:=%s", timeFilter(from, to), quoted(gateway.LogFinished),
		componentField, quoted("gateway"), quoted(s.cfg.Evidence.GatewayNamespace))
	every, size := query, bucketFor(from, to)
	if v := q.Get("outcome"); v != "" {
		filter, ok := outcomeFilters[v]
		if !ok {
			return nil, badRequest("outcome is cut, refused, failed or ended")
		}
		query += " " + filter
	}
	out := requestsAnswer{Source: answered("a request whose end was never stored, as after its gateway was killed, is not listed"),
		BucketSeconds: int64(size / time.Second), Buckets: []requestBucket{}, Requests: []listedRequest{}}
	lines, cut, err := s.storeLines(ctx, fmt.Sprintf("%s | sort by (_time) desc limit %d", query, limit+1), limit+1)
	if err == nil {
		out.Buckets, err = s.requestBuckets(ctx, every, size)
	}
	if err != nil {
		// The list is not shown without its counts, because one state speaks for both.
		out.Source, out.Buckets = missing(logStoreName, err), []requestBucket{}
		return out, nil
	}
	out.Truncated = cut || len(lines) > limit
	listed := map[string]bool{}
	for _, l := range lines[:min(len(lines), limit)] {
		at, err := time.Parse(time.RFC3339Nano, l["_time"])
		if err != nil {
			return requestsAnswer{Source: missing(logStoreName, err), BucketSeconds: out.BucketSeconds, Buckets: []requestBucket{}, Requests: []listedRequest{}}, nil
		}
		// A collector that restarted reads a file again, so the same line can be stored twice.
		id := cmp.Or(l[gateway.LogEntryID], l["_time"]+l[gateway.LogRequestID])
		if listed[id] {
			continue
		}
		listed[id] = true
		one := listedRequest{RequestID: l[gateway.LogRequestID], Hashed: storedHash.MatchString(l[gateway.LogRequestID]), EntryID: l[gateway.LogEntryID],
			Tenant: l[gateway.LogTenant], Model: l["model"], EndedAt: at, Outcome: endedAs(l), Cause: l["cut_short"]}
		one.Status, _ = strconv.Atoi(l["status"])
		// A line without its duration leaves the start unknown and does not make it the end.
		if ms, err := strconv.ParseInt(l["duration_ms"], 10, 64); err == nil && ms >= 0 {
			began := at.Add(-time.Duration(ms) * time.Millisecond)
			one.DurationMS, one.StartedAt = &ms, &began
		}
		out.Requests = append(out.Requests, one)
	}
	return out, nil
}
