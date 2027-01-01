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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

// The bounds of the operations routes; all are settings and not measurements.
const (
	// maxInvestigations is how many request reports run at once; each asks four sources several questions.
	maxInvestigations = 4
	// maxOpsReads is how many other operations reads run at once.
	maxOpsReads = 16
	// investigationTimeout bounds all the reads of one answer together, as platformctl incident does.
	investigationTimeout = 30 * time.Second
	// maxSourceAnswer is how much of one source's answer is read.
	maxSourceAnswer = 4 << 20

	maxRange     = 7 * 24 * time.Hour
	defaultRange = time.Hour
)

// opsSource says whether a source answered, so that no page takes silence for "nothing happened".
type opsSource struct {
	State  incident.State `json:"state"`
	Detail string         `json:"detail,omitempty"`
}

func answered(detail string) opsSource { return opsSource{incident.Answered, detail} }

// missing is a source that did not answer, with the reason in this server's own words.
func missing(name string, err error) opsSource {
	return opsSource{incident.Missing, name + ": " + explainRead(err).Error()}
}

// opsRoutes are the reads behind the alarm, log and request screens.
// They are listed in one place, so a test asks each of them as everyone who may not read it.
func (s *Server) opsRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"/api/v1/ops/alarms":               s.opsRead(s.opsReads, s.alarms),
		"/api/v1/ops/alarms/{name}/graph":  s.opsRead(s.opsReads, s.alarmGraph),
		"/api/v1/ops/logs":                 s.opsRead(s.opsReads, s.logs),
		"/api/v1/ops/requests":             s.opsRead(s.opsReads, s.requests),
		"/api/v1/ops/requests/{requestId}": s.opsRead(s.investigations, s.requestReport),
	}
}

// opsRead answers a platform administrator with what read returns.
//
// The sources know nothing of tenants and would answer anyone, so who asks is settled before anything is read.
// A read that finds no free slot is refused and does not wait, because a waiting one would hold its connection and be asked again.
func (s *Server) opsRead(slots chan struct{}, read func(context.Context, session, *http.Request) (any, *fault)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, who, ok := s.identified(w, r)
		if !ok {
			return
		}
		if !who.Admin {
			http.Error(w, "this shows every tenant, so only a platform administrator may read it", http.StatusForbidden)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			(&fault{status: http.StatusTooManyRequests, code: "busy", message: "as many of these reads run as may; try again in a moment", retryAfter: "5"}).write(w)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), investigationTimeout)
		defer cancel()
		answer, refused := read(ctx, sess, r)
		if refused != nil {
			refused.write(w)
			return
		}
		writeJSON(w, answer)
	}
}

func badRequest(message string) *fault {
	return &fault{status: http.StatusBadRequest, code: "bad_request", message: message}
}

// opsParams reads the parameters named and refuses any other, a repeated one and a broken query.
// A filter that is dropped without a word would answer a wider question than the one asked.
func opsParams(r *http.Request, names ...string) (url.Values, *fault) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, badRequest("the query is not well formed")
	}
	for name, values := range q {
		if !slices.Contains(names, name) || len(values) != 1 {
			return nil, badRequest("the parameters are " + strings.Join(names, ", ") + ", each at most once")
		}
	}
	return q, nil
}

// opsRange reads from and to, which default to the last hour.
func (s *Server) opsRange(q url.Values) (from, to time.Time, refused *fault) {
	to = s.now().UTC()
	var err error
	if v := q.Get("to"); v != "" {
		if to, err = time.Parse(time.RFC3339, v); err != nil {
			return from, to, badRequest("to is not an RFC 3339 time")
		}
	}
	from = to.Add(-defaultRange)
	if v := q.Get("from"); v != "" {
		if from, err = time.Parse(time.RFC3339, v); err != nil {
			return from, to, badRequest("from is not an RFC 3339 time")
		}
	}
	if d := to.Sub(from); d <= 0 || d > maxRange {
		return from, to, badRequest("to must be after from, and at most 7 days after it")
	}
	return from.UTC(), to.UTC(), nil
}

func opsLimit(q url.Values, usual, most int) (int, *fault) {
	v := q.Get("limit")
	if v == "" {
		return usual, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > most {
		return 0, badRequest(fmt.Sprintf("limit must be from 1 to %d", most))
	}
	return n, nil
}

// These are said to the browser as they are; every other error is reworded by explainRead.
var (
	errTooLarge   = errors.New("its answer is larger than the console reads")
	errNoTime     = errors.New("when the request ran is not known, so the time before it cannot be read")
	errNotAudit   = errors.New("its answer holds no list of entries")
	errTooFarBack = errors.New("the request is further back than the console reads")
)

// readSource asks one source and returns at most maxSourceAnswer bytes of its answer, and whether there were more.
func (s *Server) readSource(ctx context.Context, e incident.Endpoint, path string, q url.Values) (body []byte, cut bool, err error) {
	if e.URL == "" {
		return nil, false, incident.ErrNoAddress
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(e.URL, "/")+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/json")
	if e.Authorization != "" {
		req.Header.Set("Authorization", e.Authorization)
	}
	res, err := s.evidence.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, false, incident.StatusError(res.StatusCode)
	}
	body, err = io.ReadAll(io.LimitReader(res.Body, maxSourceAnswer+1))
	if len(body) > maxSourceAnswer {
		return body[:maxSourceAnswer], true, nil
	}
	return body, false, err
}

// readWhole is readSource for an answer that means nothing when a part of it is missing.
func (s *Server) readWhole(ctx context.Context, e incident.Endpoint, path string, q url.Values, v any) error {
	body, cut, err := s.readSource(ctx, e, path, q)
	switch {
	case err != nil:
		return err
	case cut:
		return errTooLarge
	}
	return json.Unmarshal(body, v)
}

// explainRead puts a failed read into words of this server's own.
//
// The raw error names an address inside the cluster and the query, and can hold what the source wrote.
// It goes to the server's log without its URL, because the query can hold what a client put into a request ID.
func explainRead(err error) error {
	var status incident.StatusError
	var in *url.Error
	var timeout net.Error
	switch {
	case errors.Is(err, incident.ErrNoAddress):
		return errors.New("it is not configured")
	case errors.Is(err, errNoTime), errors.Is(err, errNotAudit), errors.Is(err, errTooFarBack):
		return err
	case errors.As(err, &status):
		return status
	case errors.As(err, &in):
		slog.Error("an operations source failed", "error", in.Err)
	default:
		slog.Error("an operations source failed", "error", err)
	}
	switch {
	case errors.Is(err, errTooLarge):
		return errTooLarge
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return errors.New("it did not answer in time")
	default:
		return errors.New("it could not be reached, or its answer could not be read")
	}
}

// bounded fails a read past maxSourceAnswer, for a reader that takes whatever it is sent.
type bounded struct{ next http.RoundTripper }

func (b bounded) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := b.next.RoundTrip(r)
	if err == nil {
		res.Body = &boundedBody{ReadCloser: res.Body, left: maxSourceAnswer}
	}
	return res, err
}

type boundedBody struct {
	io.ReadCloser
	left int
}

func (b *boundedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.left -= n; b.left < 0 {
		return 0, errTooLarge
	}
	return n, err
}

// boundedClient is c with a bound on what it reads.
func boundedClient(c *http.Client) *http.Client {
	out := *c
	out.Transport = bounded{c.Transport}
	if c.Transport == nil {
		out.Transport = bounded{http.DefaultTransport}
	}
	return &out
}

// validateEvidence refuses an address that is none and a credential that would travel where others can read it.
func (c Config) validateEvidence() error {
	for name, e := range map[string]incident.Endpoint{
		"log store": c.Evidence.Logs, "trace store": c.Evidence.Traces, "billing service": c.Evidence.Billing,
	} {
		if e.URL == "" {
			continue
		}
		u, err := url.Parse(e.URL)
		// The parser's error repeats the URL, so it is not passed on.
		if err != nil || !onTheWeb(u) {
			return fmt.Errorf("the %s's URL is not one", name)
		}
		if e.Authorization != "" && !carriesSecrets(u, c.EvidencePlaintext) {
			return fmt.Errorf("the %s's URL must be https, because each request carries a credential; plaintext has a setting of its own", name)
		}
		if u.User != nil {
			return fmt.Errorf("the %s's URL must hold no credential; it is read from a file", name)
		}
	}
	return nil
}
