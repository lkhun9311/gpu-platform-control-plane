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
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"time"
)

// Notice is what every report says about itself, so nobody reads it as an invoice.
const Notice = "best-effort per-tenant usage telemetry, not a billing record: records can be lost (see lostRecords), " +
	"only engine_final and engine_partial records carry tokens, and cost is the price in force when each request was recorded"

// Window limits of the read endpoint.
const (
	// DefaultWindow is the window a request with no from answers: the day before to.
	DefaultWindow = 24 * time.Hour
	// MaxWindow is the longest window one request may ask for.
	// The aggregate is grouped by tenant, model and hour, so its size grows with the window, and an unbounded one let a
	// single GET scan the whole file.
	MaxWindow = 31 * 24 * time.Hour
	// queryTimeout bounds one report's query, so a report cannot hold a connection the writer needs.
	queryTimeout = 10 * time.Second
)

// Report is what the read endpoint answers.
type Report struct {
	// Scope says whose records these are: one gateway process's ledger file, never the fleet's.
	Scope  string    `json:"scope"`
	Notice string    `json:"notice"`
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	// LostRecords is how many records this process failed to write since it started.
	// Non-zero means every total below is short by those requests.
	// It is not persisted, so it restarts at zero with the process.
	LostRecords int64          `json:"lostRecords"`
	Hours       []HourlyRow    `json:"hours"`
	Tenants     []TenantTotals `json:"tenants"`
	// Prices is the table new records are priced with now; each record's cost was fixed when it was written.
	Prices Prices `json:"prices"`
}

// TenantTotals is one tenant's use over the whole window.
type TenantTotals struct {
	Tenant        string `json:"tenant"`
	Requests      int64  `json:"requests"`
	EngineFinal   int64  `json:"engineFinal"`
	EnginePartial int64  `json:"enginePartial"`
	Estimated     int64  `json:"estimated"`
	Unknown       int64  `json:"unknown"`
	InputTokens   int64  `json:"inputTokens"`
	OutputTokens  int64  `json:"outputTokens"`
	ContentEvents int64  `json:"contentEvents"`
	// CostUSD is null when none of the tenant's records was priced, which is unknown and not free.
	CostUSD *float64 `json:"costUSD"`
	// Unpriced is how many engine records had no price, so CostUSD leaves their tokens out.
	Unpriced int64 `json:"unpriced"`
}

// BuildReport aggregates the window.
func BuildReport(ctx context.Context, s *Store, prices Prices, lost int64, from, to time.Time) (Report, error) {
	rows, err := s.Hourly(ctx, from, to)
	if err != nil {
		return Report{}, err
	}
	rep := Report{Scope: "this gateway process's usage ledger", Notice: Notice, From: from, To: to, LostRecords: lost,
		Prices: prices, Hours: rows, Tenants: []TenantTotals{}}
	if rep.Hours == nil {
		rep.Hours = []HourlyRow{}
	}
	byTenant := map[string]*TenantTotals{}
	for _, r := range rows {
		t := byTenant[r.Tenant]
		if t == nil {
			t = &TenantTotals{Tenant: r.Tenant}
			byTenant[r.Tenant] = t
		}
		t.Requests += r.Requests
		t.EngineFinal += r.EngineFinal
		t.EnginePartial += r.EnginePartial
		t.Estimated += r.Estimated
		t.Unknown += r.Unknown
		t.InputTokens += r.InputTokens
		t.OutputTokens += r.OutputTokens
		t.ContentEvents += r.ContentEvents
		t.Unpriced += r.Unpriced
		if r.CostUSD != nil {
			c := *r.CostUSD
			if t.CostUSD != nil {
				c += *t.CostUSD
			}
			t.CostUSD = &c
		}
	}
	for _, t := range byTenant {
		rep.Tenants = append(rep.Tenants, *t)
	}
	sort.Slice(rep.Tenants, func(i, j int) bool { return rep.Tenants[i].Tenant < rep.Tenants[j].Tenant })
	return rep, nil
}

// Handler serves GET /usage?from=RFC3339&to=RFC3339.
//
// to defaults to now and from to DefaultWindow before to, and a window longer than MaxWindow is refused.
// A bound that does not parse is refused rather than defaulted, because a misspelt window answered with another one
// would read as the window asked for.
func Handler(s *Store, prices Prices, lost func() int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		from, to, msg := window(r, time.Now().UTC())
		if msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
		defer cancel()
		rep, err := BuildReport(ctx, s, prices, lost(), from, to)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	})
}

// window reads the request's bounds, or says why they are refused.
func window(r *http.Request, now time.Time) (from, to time.Time, refusal string) {
	var set [2]bool
	bounds := [2]time.Time{{}, now}
	for i, key := range []string{"from", "to"} {
		v := r.URL.Query().Get(key)
		if v == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return from, to, key + " is not an RFC 3339 time: " + err.Error()
		}
		// The ledger stores Unix nanoseconds, and a bound outside their range would wrap and select the wrong rows.
		if t.Before(time.Unix(0, 0)) || t.After(time.Unix(0, math.MaxInt64)) {
			return from, to, key + " is outside 1970 to 2262, the range the ledger's timestamps can hold"
		}
		bounds[i], set[i] = t.UTC(), true
	}
	from, to = bounds[0], bounds[1]
	if !set[0] {
		from = to.Add(-DefaultWindow)
	}
	if !from.Before(to) {
		return from, to, "from must be before to"
	}
	if to.Sub(from) > MaxWindow {
		return from, to, "the window is longer than " + MaxWindow.String() + "; ask for it in parts"
	}
	return from, to, ""
}
