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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

const (
	tenantsPath     = "/api/v1/tenants"
	keySnapshotPath = "/api/v1/key-snapshot"
	usageSourcePath = "/api/v1/usage/sources"
)

// recordRead is one read of the control API or of billing, for somebody already identified.
type recordRead func(ctx context.Context, sess session, who caller, r *http.Request) (any, *fault)

// recordRoutes are the reads of tenants, keys, usage records and invoices.
//
// Each answer is made anew from named fields, so what a tenant's people see here does not depend on what a source sends.
func (s *Server) recordRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		tenantsPath:                                 s.record(s.tenants),
		keySnapshotPath:                             s.record(forAdmin(s.keySnapshot)),
		usageSourcePath:                             s.record(forAdmin(s.usageSources)),
		tenantsPath + "/{tenant}/keys":              s.record(ofTenant(s.keys)),
		tenantsPath + "/{tenant}/usage/gaps":        s.record(ofTenant(s.usageGaps)),
		tenantsPath + "/{tenant}/usage/settlements": s.record(ofTenant(s.usageSettlements)),
		tenantsPath + "/{tenant}/invoices":          s.record(ofTenant(s.invoices)),
		tenantsPath + "/{tenant}/invoices/window":   s.record(ofTenant(s.invoice)),
		// The control API shapes these three for the tenant itself.
		tenantsPath + "/{tenant}/training-jobs": s.record(ofTenant(s.passOn("training-jobs"))),
		tenantsPath + "/{tenant}/queues":        s.record(ofTenant(s.passOn("queues"))),
		tenantsPath + "/{tenant}/quota":         s.record(ofTenant(s.passOn("quota"))),
		tenantsPath + "/{tenant}/usage/panel":   s.record(ofTenant(s.usagePanel)),
	}
}

func (s *Server) record(read recordRead) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, who, ok := s.identified(w, r)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), investigationTimeout)
		defer cancel()
		answer, refused := read(ctx, sess, who, r)
		if refused != nil {
			refused.write(w)
			return
		}
		if made, ok := answer.(relayed); ok {
			relay(w, made.client, made.req, "the control API")
			return
		}
		writeJSON(w, answer)
	}
}

// relayed is an answer that is passed on as it comes.
type relayed struct {
	client *http.Client
	req    *http.Request
}

func forbidden(message string) *fault {
	return &fault{status: http.StatusForbidden, code: "forbidden", message: message}
}

func forAdmin(read recordRead) recordRead {
	return func(ctx context.Context, sess session, who caller, r *http.Request) (any, *fault) {
		if !who.Admin {
			return nil, forbidden("this shows every tenant, so only a platform administrator may read it")
		}
		return read(ctx, sess, who, r)
	}
}

// ofTenant lets through an administrator and the tenant's own people.
//
// The control API decides the same again, but billing cannot: this server asks it with an account that may read every tenant.
func ofTenant(read recordRead) recordRead {
	return func(ctx context.Context, sess session, who caller, r *http.Request) (any, *fault) {
		tenant := r.PathValue("tenant")
		if !tenantName.MatchString(tenant) {
			return nil, &fault{status: http.StatusNotFound, code: "not_found", message: "that is not a tenant's name"}
		}
		if !who.Admin && who.Tenant != tenant {
			return nil, forbidden("this belongs to another tenant")
		}
		return read(ctx, sess, who, r)
	}
}

// askControlAPI reads one path as the signed-in person, and says a refusal in this server's own words.
func (s *Server) askControlAPI(ctx context.Context, sess session, path string, q url.Values, into any) *fault {
	req, err := s.controlAPIRequest(ctx, sess, path)
	if err != nil {
		return &fault{status: http.StatusInternalServerError, code: "internal", message: "the control API could not be asked"}
	}
	req.URL.RawQuery = q.Encode()
	err = getWhole(s.api, req, into)
	switch {
	case err == nil:
		return nil
	case refusedWith(err, http.StatusUnauthorized):
		return &fault{status: http.StatusUnauthorized, code: "session_ended", message: "sign in again to read this"}
	case refusedWith(err, http.StatusForbidden):
		return forbidden("the control API does not let this account read it")
	case refusedWith(err, http.StatusNotFound):
		return &fault{status: http.StatusNotFound, code: "not_found", message: "the control API has no such record"}
	case refusedWith(err, http.StatusBadRequest):
		return badRequest("the control API refused the question, such as a window that is too long")
	}
	slog.Error("a read of the control API failed", "error", err)
	return &fault{status: http.StatusBadGateway, code: "control_api_missing", message: "the control API did not answer, so this is not known"}
}

// getWhole is getJSON for a list, which can be larger than a token's answer and means nothing cut.
func getWhole(client *http.Client, req *http.Request, into any) error {
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return &statusError{res.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxSourceAnswer+1))
	switch {
	case err != nil:
		return err
	case len(body) > maxSourceAnswer:
		return errTooLarge
	}
	return json.Unmarshal(body, into)
}

// passOn relays an answer that the control API made for the tenant's own people, codes such as no_namespace included.
func (s *Server) passOn(what string) recordRead {
	return func(ctx context.Context, sess session, _ caller, r *http.Request) (any, *fault) {
		if refused := noParams(r); refused != nil {
			return nil, refused
		}
		req, err := s.controlAPIRequest(ctx, sess, tenantsPath+"/"+r.PathValue("tenant")+"/"+what)
		if err != nil {
			return nil, &fault{status: http.StatusInternalServerError, code: "internal", message: "the control API could not be asked"}
		}
		return relayed{s.api, req}, nil
	}
}

type tenantRow struct {
	ID          string    `json:"id"`
	DisplayName string    `json:"displayName"`
	CreatedAt   time.Time `json:"createdAt"`
	// CreatedBy is an administrator's account, so only administrators get it.
	CreatedBy string `json:"createdBy,omitempty"`
}

// tenants answers a bare list, because the usage page reads it as one.
func (s *Server) tenants(ctx context.Context, sess session, who caller, r *http.Request) (any, *fault) {
	if refused := noParams(r); refused != nil {
		return nil, refused
	}
	rows := []tenantRow{}
	if refused := s.askControlAPI(ctx, sess, tenantsPath, nil, &rows); refused != nil {
		return nil, refused
	}
	if !who.Admin {
		for i := range rows {
			rows[i].CreatedBy = ""
		}
	}
	return rows, nil
}

type keyRow struct {
	ID string `json:"id"`
	// KeyPrefix is the start of the key, for a person to tell keys apart.
	KeyPrefix string     `json:"keyPrefix"`
	Scopes    []string   `json:"scopes"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"createdAt"`
	RevokedAt *time.Time `json:"revokedAt"`
	// CreatedBy and RevokedBy can be an administrator's account, so only administrators get them.
	CreatedBy string `json:"createdBy,omitempty"`
	RevokedBy string `json:"revokedBy,omitempty"`
}

type keyAnswer struct {
	Truncated bool     `json:"truncated"`
	Keys      []keyRow `json:"keys"`
}

func (s *Server) keys(ctx context.Context, sess session, who caller, r *http.Request) (any, *fault) {
	if refused := noParams(r); refused != nil {
		return nil, refused
	}
	rows := []keyRow{}
	if refused := s.askControlAPI(ctx, sess, tenantsPath+"/"+r.PathValue("tenant")+"/keys", nil, &rows); refused != nil {
		return nil, refused
	}
	// Active keys come first, so that a long history of revoked ones never cuts off a key that works.
	place := func(k keyRow) int {
		if k.Status == "active" {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(rows, func(a, b keyRow) int {
		return cmp.Or(cmp.Compare(place(a), place(b)), b.CreatedAt.Compare(a.CreatedAt))
	})
	cut := len(rows) > maxListed
	rows = rows[:min(len(rows), maxListed)]
	if !who.Admin {
		for i := range rows {
			rows[i].CreatedBy, rows[i].RevokedBy = "", ""
		}
	}
	return keyAnswer{cut, rows}, nil
}

type keySnapshot struct {
	DatabaseVersion  int64      `json:"databaseVersion"`
	PublishedVersion int64      `json:"publishedVersion"`
	PublishedAt      *time.Time `json:"publishedAt"`
	// InStep says that the gateway's copy holds every key change.
	InStep bool `json:"inStep"`
	// Problem is nil when the last pass had none.
	Problem *string `json:"problem"`
}

// keySnapshot says how far the gateway's copy of the keys is.
// The control API's error text can hold an address inside the cluster, so it is told as one of a few codes.
func (s *Server) keySnapshot(ctx context.Context, sess session, _ caller, r *http.Request) (any, *fault) {
	if refused := noParams(r); refused != nil {
		return nil, refused
	}
	var status struct {
		DatabaseVersion, PublishedVersion int64
		PublishedAt                       *time.Time
		LastError                         string
	}
	if refused := s.askControlAPI(ctx, sess, keySnapshotPath, nil, &status); refused != nil {
		return nil, refused
	}
	out := keySnapshot{status.DatabaseVersion, status.PublishedVersion, status.PublishedAt, status.PublishedVersion == status.DatabaseVersion, nil}
	if status.LastError != "" {
		problem := "other"
		for prefix, code := range map[string]string{
			"publishing is off": "publishing_off", "read keys:": "database_unreadable",
			"write secret:": "gateway_copy_unwritable", "secret is at version": "gateway_copy_ahead",
		} {
			if strings.HasPrefix(status.LastError, prefix) {
				problem = code
			}
		}
		out.Problem = &problem
	}
	return out, nil
}

type usageSource struct {
	Source        string     `json:"source"`
	Configured    bool       `json:"configured"`
	HoldsInvoices bool       `json:"holdsInvoices"`
	CaughtUp      *time.Time `json:"caughtUp"`
	StoppedAt     *time.Time `json:"stoppedAt"`
}

type usageSourceAnswer struct {
	Truncated bool          `json:"truncated"`
	Sources   []usageSource `json:"sources"`
}

func (s *Server) usageSources(ctx context.Context, sess session, _ caller, r *http.Request) (any, *fault) {
	if refused := noParams(r); refused != nil {
		return nil, refused
	}
	rows := []usageSource{}
	if refused := s.askControlAPI(ctx, sess, usageSourcePath, nil, &rows); refused != nil {
		return nil, refused
	}
	return usageSourceAnswer{len(rows) > maxListed, rows[:min(len(rows), maxListed)]}, nil
}

// billingWindow reads the two bounds a usage or invoice read must name.
// They are passed on as they came, because a settlement and an invoice are found by their exact window.
func billingWindow(r *http.Request) (url.Values, *fault) {
	q, refused := opsParams(r, "from", "to")
	if refused != nil {
		return nil, refused
	}
	from, errFrom := time.Parse(time.RFC3339, q.Get("from"))
	to, errTo := time.Parse(time.RFC3339, q.Get("to"))
	if errFrom != nil || errTo != nil || !to.After(from) {
		return nil, badRequest("from and to are both needed, as RFC 3339 times, and to is the later one")
	}
	return q, nil
}

type usageGap struct {
	From time.Time `json:"from"`
	// To is nil while the gap is still open.
	To *time.Time `json:"to"`
	// The rest is about a gateway that every tenant shares, its missing rows included, so only administrators get it.
	*gapOrigin
}

type gapOrigin struct {
	Source string `json:"source"`
	Key    string `json:"key"`
	// Records is nil when nobody knows how many rows are missing.
	Records *int64 `json:"records"`
	Reason  string `json:"reason"`
}

type usageGapAnswer struct {
	Truncated bool       `json:"truncated"`
	Gaps      []usageGap `json:"gaps"`
}

func (s *Server) usageGaps(ctx context.Context, sess session, who caller, r *http.Request) (any, *fault) {
	q, refused := billingWindow(r)
	if refused != nil {
		return nil, refused
	}
	var rows []struct {
		From time.Time
		To   *time.Time
		gapOrigin
	}
	if refused := s.askControlAPI(ctx, sess, tenantsPath+"/"+r.PathValue("tenant")+"/usage/gaps", q, &rows); refused != nil {
		return nil, refused
	}
	out := make([]usageGap, 0, len(rows))
	for _, row := range rows[:min(len(rows), maxListed)] {
		one := usageGap{From: row.From, To: row.To}
		if who.Admin {
			one.gapOrigin = &row.gapOrigin
		}
		out = append(out, one)
	}
	return usageGapAnswer{len(rows) > maxListed, out}, nil
}

// What a settlement decided on.
const (
	aboutGap       = "gap"
	aboutUncounted = "uncountedRequests"
)

type settlement struct {
	About             string    `json:"about"`
	UncountedRequests *int64    `json:"uncountedRequests"`
	Adjustment        string    `json:"adjustment"`
	Unit              string    `json:"unit"`
	SettledAt         time.Time `json:"settledAt"`
	// The rest is the administrator's own record of the decision.
	*settlementOrigin
}

// settlementOrigin holds what a tenant's people may not see: the id counts every tenant's decisions, and the reason is free text that can name anybody.
type settlementOrigin struct {
	ID        int64  `json:"id"`
	Source    string `json:"source,omitempty"`
	GapKey    string `json:"gapKey,omitempty"`
	Reason    string `json:"reason"`
	SettledBy string `json:"settledBy,omitempty"`
}

type settlementAnswer struct {
	Truncated   bool         `json:"truncated"`
	Settlements []settlement `json:"settlements"`
}

// about says what a decision was on by the count, because a tenant's answer does not name the gap.
func about(uncounted *int64) string {
	if uncounted == nil {
		return aboutGap
	}
	return aboutUncounted
}

func (s *Server) usageSettlements(ctx context.Context, sess session, who caller, r *http.Request) (any, *fault) {
	q, refused := billingWindow(r)
	if refused != nil {
		return nil, refused
	}
	var rows []struct {
		ID                      int64
		Source, GapKey          string
		UncountedRequests       *int64
		Adjustment              json.Number
		Unit, Reason, SettledBy string
		SettledAt               time.Time
	}
	if refused := s.askControlAPI(ctx, sess, tenantsPath+"/"+r.PathValue("tenant")+"/usage/settlements", q, &rows); refused != nil {
		return nil, refused
	}
	out := make([]settlement, 0, len(rows))
	for _, row := range rows[:min(len(rows), maxListed)] {
		// Money stays the text it came as, because a JSON number is a double to a browser.
		one := settlement{about(row.UncountedRequests), row.UncountedRequests, row.Adjustment.String(), row.Unit, row.SettledAt, nil}
		if who.Admin {
			one.settlementOrigin = &settlementOrigin{row.ID, row.Source, row.GapKey, row.Reason, row.SettledBy}
		}
		out = append(out, one)
	}
	return settlementAnswer{len(rows) > maxListed, out}, nil
}

type invoiceRow struct {
	WindowFrom string `json:"windowFrom"`
	WindowTo   string `json:"windowTo"`
	Status     string `json:"status"`
	Final      bool   `json:"final"`
	// The totals are nil until the invoice is final.
	TotalUSD *string `json:"totalUsd"`
	TotalKRW *string `json:"totalKrw"`
}

type invoiceListAnswer struct {
	Source    opsSource    `json:"source"`
	Truncated bool         `json:"truncated"`
	Invoices  []invoiceRow `json:"invoices"`
}

const billingSource = "billing"

func (s *Server) invoices(ctx context.Context, _ session, _ caller, r *http.Request) (any, *fault) {
	if refused := noParams(r); refused != nil {
		return nil, refused
	}
	var list struct {
		Tenant    string
		Truncated bool
		Windows   []invoiceRow
	}
	tenant := r.PathValue("tenant")
	err := s.readWhole(ctx, s.cfg.Evidence.Billing, "/invoices/"+tenant+"/windows", url.Values{}, &list)
	if err == nil && (list.Tenant != tenant || list.Windows == nil) {
		err = errNotAList
	}
	if err != nil {
		return invoiceListAnswer{missing(billingSource, err), false, []invoiceRow{}}, nil
	}
	return invoiceListAnswer{answered(""), list.Truncated, list.Windows}, nil
}

type invoiceModel struct {
	Model          string `json:"model"`
	Lines          int64  `json:"lines"`
	InputTokens    int64  `json:"inputTokens"`
	OutputTokens   int64  `json:"outputTokens"`
	AmountUSDExact string `json:"amountUsdExact"`
}

type invoiceAccuracy struct {
	Accuracy       *string `json:"accuracy"`
	Lines          int64   `json:"lines"`
	InputTokens    int64   `json:"inputTokens"`
	OutputTokens   int64   `json:"outputTokens"`
	AmountUSDExact string  `json:"amountUsdExact"`
}

type exchangeRate struct {
	RateDate   string `json:"rateDate"`
	KRWPerUSD  string `json:"krwPerUsd"`
	Source     string `json:"source"`
	SourceDate string `json:"sourceDate"`
}

type invoiceDetail struct {
	Tenant string `json:"tenant"`
	invoiceRow
	PriceVersion   int64             `json:"priceVersion"`
	Requests       *int64            `json:"requests"`
	InputTokens    *int64            `json:"inputTokens"`
	OutputTokens   *int64            `json:"outputTokens"`
	AmountUSDExact *string           `json:"amountUsdExact"`
	FX             *exchangeRate     `json:"fx"`
	VATIncluded    bool              `json:"vatIncluded"`
	ByModel        []invoiceModel    `json:"byModel"`
	ByAccuracy     []invoiceAccuracy `json:"byAccuracy"`
}

type invoiceAnswer struct {
	Source  opsSource `json:"source"`
	Invoice *struct {
		invoiceDetail
		Settlements []settlement `json:"settlements"`
	} `json:"invoice"`
}

func (s *Server) invoice(ctx context.Context, _ session, who caller, r *http.Request) (any, *fault) {
	q, refused := billingWindow(r)
	if refused != nil {
		return nil, refused
	}
	var found struct {
		invoiceDetail
		Settlements []struct {
			ID                int64
			Gap               *struct{ Source, Key string }
			UncountedRequests *int64
			AdjustmentUSD     string
			Reason            string
			SettledAt         time.Time
		} `json:"settlements"`
	}
	tenant := r.PathValue("tenant")
	err := s.readWhole(ctx, s.cfg.Evidence.Billing, "/invoices/"+tenant, url.Values{"window": {q.Get("from") + "/" + q.Get("to")}}, &found)
	var status incident.StatusError
	switch {
	case errors.As(err, &status) && status == http.StatusNotFound:
		return nil, &fault{status: http.StatusNotFound, code: "not_found", message: "there is no invoice for exactly this window"}
	case errors.As(err, &status) && status == http.StatusBadRequest:
		return nil, badRequest("billing refused the window")
	case err == nil && found.Tenant != tenant:
		err = errNotAnObject
	}
	if err != nil {
		return invoiceAnswer{Source: missing(billingSource, err)}, nil
	}
	out := invoiceAnswer{Source: answered("")}
	out.Invoice = &struct {
		invoiceDetail
		Settlements []settlement `json:"settlements"`
	}{found.invoiceDetail, []settlement{}}
	for _, row := range found.Settlements {
		origin := &settlementOrigin{ID: row.ID, Reason: row.Reason}
		if row.Gap != nil {
			origin.Source, origin.GapKey = row.Gap.Source, row.Gap.Key
		}
		one := settlement{about(row.UncountedRequests), row.UncountedRequests, row.AdjustmentUSD, "USD", row.SettledAt, nil}
		if who.Admin {
			one.settlementOrigin = origin
		}
		out.Invoice.Settlements = append(out.Invoice.Settlements, one)
	}
	return out, nil
}
