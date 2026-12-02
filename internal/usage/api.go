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
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"time"
)

// Report is what the read endpoint answers.
type Report struct {
	// Scope says whose records these are: one gateway process's ledger file, never the fleet's.
	Scope string    `json:"scope"`
	From  time.Time `json:"from"`
	To    time.Time `json:"to"`
	// LostRecords is how many records this process failed to write since it started.
	// Non-zero means every total below is short by those requests.
	LostRecords int64          `json:"lostRecords"`
	Hours       []HourlyCost   `json:"hours"`
	Tenants     []TenantTotals `json:"tenants"`
	Prices      Prices         `json:"prices"`
}

// HourlyCost is an hourly row with its cost; CostUSD is null when the model is unpriced.
type HourlyCost struct {
	HourlyRow
	CostUSD *float64 `json:"costUSD"`
}

// TenantTotals is one tenant's use over the whole window.
type TenantTotals struct {
	Tenant       string  `json:"tenant"`
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"inputTokens"`
	OutputTokens int64   `json:"outputTokens"`
	CostUSD      float64 `json:"costUSD"`
	// UnpricedOutputTokens are output tokens of models the price table does not name, which CostUSD leaves out.
	UnpricedOutputTokens int64 `json:"unpricedOutputTokens"`
	UnpricedInputTokens  int64 `json:"unpricedInputTokens"`
}

// BuildReport aggregates the window and prices it.
func BuildReport(s *Store, prices Prices, lost int64, from, to time.Time) (Report, error) {
	rows, err := s.Hourly(from, to)
	if err != nil {
		return Report{}, err
	}
	rep := Report{Scope: "this gateway process's usage ledger", From: from, To: to, LostRecords: lost, Prices: prices,
		Hours: make([]HourlyCost, 0, len(rows))}
	byTenant := map[string]*TenantTotals{}
	for _, r := range rows {
		hc := HourlyCost{HourlyRow: r}
		t := byTenant[r.Tenant]
		if t == nil {
			t = &TenantTotals{Tenant: r.Tenant}
			byTenant[r.Tenant] = t
		}
		t.Requests += r.Requests
		t.InputTokens += r.InputTokens
		t.OutputTokens += r.OutputTokens
		if c, ok := prices.Cost(r.Model, r.InputTokens, r.OutputTokens); ok {
			hc.CostUSD = &c
			t.CostUSD += c
		} else {
			t.UnpricedInputTokens += r.InputTokens
			t.UnpricedOutputTokens += r.OutputTokens
		}
		rep.Hours = append(rep.Hours, hc)
	}
	for _, t := range byTenant {
		rep.Tenants = append(rep.Tenants, *t)
	}
	sort.Slice(rep.Tenants, func(i, j int) bool { return rep.Tenants[i].Tenant < rep.Tenants[j].Tenant })
	return rep, nil
}

// Handler serves GET /usage?from=RFC3339&to=RFC3339.
//
// Both bounds are optional: from defaults to the epoch and to to now, so a bare GET is everything recorded.
// A bound that does not parse is refused rather than defaulted, because a misspelt window answered with all time
// would read as that window's bill.
func Handler(s *Store, prices Prices, lost func() int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		from, to := time.Unix(0, 0).UTC(), time.Now().UTC()
		for _, b := range []struct {
			key string
			dst *time.Time
		}{{"from", &from}, {"to", &to}} {
			v := r.URL.Query().Get(b.key)
			if v == "" {
				continue
			}
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				http.Error(w, b.key+" is not an RFC 3339 time: "+err.Error(), http.StatusBadRequest)
				return
			}
			// The ledger stores Unix nanoseconds, and a bound outside their range would wrap and select the wrong rows.
			if t.Before(time.Unix(0, 0)) || t.After(time.Unix(0, math.MaxInt64)) {
				http.Error(w, b.key+" is outside 1970 to 2262, the range the ledger's timestamps can hold", http.StatusBadRequest)
				return
			}
			*b.dst = t.UTC()
		}
		if !from.Before(to) {
			http.Error(w, "from must be before to", http.StatusBadRequest)
			return
		}
		rep, err := BuildReport(s, prices, lost(), from, to)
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
