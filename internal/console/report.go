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
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

const (
	auditName = "the audit log"
	auditPath = "/api/v1/audit/recent"

	// beforeRequest is how long before a request began its changes are looked for.
	beforeRequest = time.Hour
	// auditPage is the control API's largest page, and maxAuditPages how many are read to come to an older request.
	auditPage     = 200
	maxAuditPages = 10
	// auditDisorder is how far two entries' times can be out of the order of their numbers.
	auditDisorder = time.Minute

	// maxTimeline is more than the log lines a report holds, so what it cuts is mostly spans.
	maxTimeline = 2000
)

type auditEntry struct {
	ID         int64     `json:"id"`
	At         time.Time `json:"at"`
	Actor      string    `json:"actor"`
	ActorRole  string    `json:"actorRole"`
	Action     string    `json:"action"`
	TenantID   *string   `json:"tenantId"`
	TargetType string    `json:"targetType"`
	TargetID   string    `json:"targetId"`
	Detail     string    `json:"detail"`
}

type changesAnswer struct {
	Source    opsSource    `json:"source"`
	Truncated bool         `json:"truncated"`
	From      *time.Time   `json:"from,omitempty"`
	To        *time.Time   `json:"to,omitempty"`
	Entries   []auditEntry `json:"entries"`
}

// reportAnswer is the report platformctl incident prints, unchanged, with the changes beside it.
type reportAnswer struct {
	incident.Report
	// Truncated says that the timeline was cut, which no verdict rests on.
	Truncated bool          `json:"truncated"`
	Changes   changesAnswer `json:"changes"`
}

// requestReport judges one request with the code of platformctl incident, so that the two never disagree.
func (s *Server) requestReport(ctx context.Context, sess session, r *http.Request) (any, *fault) {
	q, refused := opsParams(r, "tenant", "entryId")
	if refused != nil {
		return nil, refused
	}
	ask := incident.Ask{RequestID: r.PathValue("requestId"), Tenant: q.Get("tenant"), EntryID: q.Get("entryId")}
	switch {
	case ask.RequestID == "" || len(ask.RequestID) > maxRequestID:
		return nil, badRequest("the request ID is empty or too long")
	case ask.Tenant != "" && !tenantName.MatchString(ask.Tenant):
		return nil, badRequest("tenant is not the name of one")
	case ask.EntryID != "" && !entryID.MatchString(ask.EntryID):
		return nil, badRequest("entryId is not one the gateway gives")
	case storedHash.MatchString(ask.RequestID):
		// The sources look an ID up by its own hash, so the hash of one finds nothing, and "nothing found" would be a wrong answer.
		return nil, &fault{status: http.StatusUnprocessableEntity, code: "request_id_not_kept",
			message: "only the hash of this request ID was stored; the report needs the ID its client sent"}
	}
	sources := s.cfg.Evidence
	sources.Client, sources.Explain = boundedClient(s.evidence), explainRead
	// The ledger is the control API's, and is read as the person who asks and with no right of the console's own.
	sources.Usage = incident.Endpoint{URL: s.cfg.ControlAPIURL, Authorization: "Bearer " + sess.token, Client: boundedClient(s.api)}
	out := reportAnswer{Report: incident.Investigate(ctx, sources, ask)}
	out.Changes = s.changes(ctx, sess, out.Began, out.Ended)
	out.Timeline, out.Truncated = shorten(out.Timeline)
	return out, nil
}

// shorten cuts a timeline to maxTimeline events, spans first, because a trace can hold thousands and a request's end is a log line.
func shorten(events []incident.Event) ([]incident.Event, bool) {
	over := len(events) - maxTimeline
	if over <= 0 {
		return events, false
	}
	kept := slices.Clone(events)
	for i := len(kept) - 1; i >= 0 && over > 0; i-- {
		if kept[i].Source == "trace" {
			kept = slices.Delete(kept, i, i+1)
			over--
		}
	}
	return kept[:min(len(kept), maxTimeline)], true
}

// changes reads the audit entries from an hour before the request began to its last evidence, as the person who asks.
// A change while the request ran is in it, because that is the one most likely to have ended it.
func (s *Server) changes(ctx context.Context, sess session, began, ended time.Time) changesAnswer {
	out := changesAnswer{Source: answered(""), Entries: []auditEntry{}}
	if began.IsZero() {
		out.Source = missing(auditName, errNoTime)
		return out
	}
	from := began.Add(-beforeRequest)
	out.From, out.To = &from, &ended
	var before *int64
	reached := false
	for range maxAuditPages {
		page, err := s.auditPage(ctx, sess, before)
		if err != nil {
			// A part of the entries could lack the one that matters, so none is shown.
			out.Source, out.Entries = missing(auditName, err), []auditEntry{}
			return out
		}
		for _, e := range page.Entries {
			if !e.At.After(ended) {
				reached = true
				if !e.At.Before(from) {
					out.Entries = append(out.Entries, e)
				}
			}
		}
		if page.Next == nil || len(page.Entries) == 0 || page.Entries[len(page.Entries)-1].At.Before(from.Add(-auditDisorder)) {
			return out
		}
		before = page.Next
	}
	if !reached {
		out.Source = missing(auditName, errTooFarBack)
		return out
	}
	out.Truncated = true
	return out
}

type auditAnswer struct {
	Entries []auditEntry `json:"entries"`
	Next    *int64       `json:"next"`
}

func (s *Server) auditPage(ctx context.Context, sess session, before *int64) (auditAnswer, error) {
	req, err := s.controlAPIRequest(ctx, sess, auditPath)
	if err != nil {
		return auditAnswer{}, err
	}
	q := url.Values{"limit": {strconv.Itoa(auditPage)}}
	if before != nil {
		q.Set("before", strconv.FormatInt(*before, 10))
	}
	req.URL.RawQuery = q.Encode()
	res, err := boundedClient(s.api).Do(req)
	if err != nil {
		return auditAnswer{}, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return auditAnswer{}, incident.StatusError(res.StatusCode)
	}
	var page auditAnswer
	if err := json.NewDecoder(res.Body).Decode(&page); err != nil {
		return auditAnswer{}, err
	}
	if page.Entries == nil {
		return auditAnswer{}, errNotAudit
	}
	return page, nil
}
