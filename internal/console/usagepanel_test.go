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
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

const panelPath = tenantsPath + "/team-a/usage/panel"

// panelStates is which parts of an answer came from a source that answered, and which values are there.
func panelStates(p usagePanel) map[string][2]bool {
	return map[string][2]bool{
		"quota":      {p.Limits.Source.State == incident.Answered, p.Limits.Value != nil},
		"prometheus": {p.Rate.Source.State == incident.Answered, p.Rate.Value != nil},
		"budget":     {p.Budget.Source.State == incident.Answered, p.Budget.Value != nil},
		"billing":    {p.Charged.Source.State == incident.Answered, p.Charged.Value != nil},
		"usage":      {p.Tokens.Source.State == incident.Answered, p.Tokens.Value != nil},
	}
}

// Mutations that turn it red: ask billing for another month than the control API; read the budget into a float; drop the refused requests from the query.
func TestTheUsagePanelHoldsEachSourcesFigures(t *testing.T) {
	r, s := recordRig(t)
	r.clock = time.Until(time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC))
	r.signIn(tenantUser)
	_, body := r.do(http.MethodGet, panelPath, nil)
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	fine := `"source":{"state":"` + incident.Answered + `"}`
	if err := json.Unmarshal([]byte(`{"tenant":"team-a","from":"2026-12-01T00:00:00Z","to":"2027-01-01T00:00:00Z",
		"limits":{`+fine+`,"value":{"state":"ACTIVE","gpuLimit":8,"gpusUsed":5,"requestsPerMinute":60,"burst":10,"maxOutputTokens":null,"maxOpenRequests":4,"message":null}},
		"requestRate":{`+fine+`,"value":{"perMinute":42.5,"windowSeconds":120,"countedApart":false}},
		"budget":{`+fine+`,"value":{"monthlyUsd":"500.50"}},
		"charged":{`+fine+`,"value":{"chargedUsd":"401.20","invoices":24,"notCounted":1,"through":"2026-12-25T00:00:00Z"}},
		"tokens":{`+fine+`,"value":{"requests":5,"inputTokens":1160,"outputTokens":90,"cache":{"reportingRows":2,"silentRows":3,"inputTokens":160,"cachedTokens":64}}}}`), &want); err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Errorf("the panel is\n%s, want\n%s", a, b)
	}
	month := "?from=2026-12-01T00%3A00%3A00Z&to=2027-01-01T00%3A00%3A00Z"
	asked := strings.Join(s.seen, "\n")
	for _, one := range []string{tenantsPath + "/team-a/usage" + month, "/invoices/team-a/charged" + month} {
		if !strings.Contains(asked, one) {
			t.Errorf("%s was not asked: %s", one, asked)
		}
	}
	query, _ := url.QueryUnescape(asked)
	if one := rateQuery("gw", "team-a"); !strings.Contains(query, one) {
		t.Errorf("the rate's query is not %s: %s", one, query)
	}
}

// Mutations that turn it red: answer the whole panel with a part's fault; give a missing part an empty value.
func TestASourceOfThePanelThatIsDownTakesNoOtherWithIt(t *testing.T) {
	sources := map[string]string{
		"quota": tenantsPath + "/team-a/quota", "budget": tenantsPath + "/team-a/budget", "usage": tenantsPath + "/team-a/usage",
		"billing": "/invoices/team-a/charged", "prometheus": prometheusQueryPath,
	}
	r, s := recordRig(t)
	r.signIn(tenantUser)
	for name, path := range sources {
		whole := s.answers[path]
		for how, answer := range map[string]http.HandlerFunc{
			"failing":  func(w http.ResponseWriter, _ *http.Request) { http.Error(w, planted, http.StatusInternalServerError) },
			"absent":   func(w http.ResponseWriter, _ *http.Request) { http.Error(w, planted, http.StatusNotFound) },
			"nonsense": says(planted),
			"another":  says(`["` + planted + `"]`),
		} {
			s.answers[path] = answer
			res, body := r.do(http.MethodGet, panelPath, nil)
			var got usagePanel
			if err := json.Unmarshal([]byte(body), &got); err != nil || res.StatusCode != http.StatusOK || strings.Contains(body, planted) {
				t.Fatalf("%s %s: answered %d %s", name, how, res.StatusCode, body)
			}
			for part, state := range panelStates(got) {
				if want := part != name; state != [2]bool{want, want} {
					t.Errorf("%s %s: %s answered %v and has a value %v", name, how, part, state[0], state[1])
				}
			}
		}
		s.answers[path] = whole
	}
	// Another tenant's figures under this tenant's path are a wrong answer.
	for name, path := range map[string]string{"budget": sources["budget"], "usage": sources["usage"], "billing": sources["billing"]} {
		whole := s.answers[path]
		s.answers[path] = says(`{"tenant":"team-b","monthlyUsd":1,"chargedUsd":"1","totals":{"requests":1},"cachedInput":{}}`)
		if got := panelStates(get[usagePanel](r, panelPath)); got[name] != [2]bool{} {
			t.Errorf("%s took another tenant's answer: %v", name, got)
		}
		s.answers[path] = whole
	}
}

// Mutations that turn it red: read an empty answer of Prometheus as 0; read a budget or a charge that is null as "0".
func TestWhatNoSourceReportedIsNullInThePanel(t *testing.T) {
	r, s := recordRig(t)
	r.signIn(tenantUser)
	s.answers[prometheusQueryPath] = says(`{"status":"success","data":{"resultType":"vector","result":[]}}`)
	s.answers[tenantsPath+"/team-a/budget"] = says(`{"tenant":"team-a","monthlyUsd":null,"setAt":null}`)
	s.answers["/invoices/team-a/charged"] = says(`{"tenant":"team-a","chargedUsd":null,"invoices":0,"notCounted":0,"through":null}`)
	s.answers[tenantsPath+"/team-a/usage"] = says(`{"tenant":"team-a","totals":{"requests":1,"inputTokens":9,"outputTokens":1},"cachedInput":{"reportingRows":0,"silentRows":1,"inputTokens":null,"cachedTokens":null}}`)
	got := get[usagePanel](r, panelPath)
	for part, state := range panelStates(got) {
		if state != [2]bool{true, true} {
			t.Fatalf("%s is %v", part, state)
		}
	}
	if got.Rate.Value.PerMinute != nil || got.Budget.Value.MonthlyUSD != nil || got.Charged.Value.ChargedUSD != nil ||
		got.Tokens.Value.Cache.InputTokens != nil || got.Tokens.Value.Cache.CachedTokens != nil {
		t.Errorf("something nobody reported has a value: %+v", got)
	}
}

// Mutation that turns it red: show a refusal of the control API as a part that did not answer.
func TestARefusalOfTheControlAPIIsTheWholePanels(t *testing.T) {
	r, s := recordRig(t)
	r.signIn(tenantUser)
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		s.answers[tenantsPath+"/team-a/budget"] = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
		if got := r.status(panelPath); got != status {
			t.Errorf("the control API answered %d and the panel %d", status, got)
		}
	}
}

// Mutations that turn it red: ask about the replicas of now only; take the answer's value for a yes; leave out what the scrapes of the gauge missed; pass over a question that failed.
func TestARateOfReplicasThatCountApartSaysSo(t *testing.T) {
	r, s := recordRig(t)
	r.signIn(tenantUser)
	rate := s.answers[prometheusQueryPath]
	for name, c := range map[string]struct {
		apart http.HandlerFunc
		want  [2]bool
	}{
		"apart":    {says(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"2"]}]}}`), [2]bool{true, true}},
		"together": {says(`{"status":"success","data":{"resultType":"vector","result":[]}}`), [2]bool{true, false}},
		"unknown":  {says(`{"status":"error"}`), [2]bool{false, false}},
	} {
		var asked string
		s.answers[prometheusQueryPath] = func(w http.ResponseWriter, req *http.Request) {
			if q := req.FormValue("query"); strings.Contains(q, "min_over_time") {
				asked = q
				c.apart(w, req)
				return
			}
			rate(w, req)
		}
		got := get[usagePanel](r, panelPath).Rate
		if state := [2]bool{got.Value != nil, got.Value != nil && got.Value.CountedApart}; state != c.want {
			t.Errorf("%s: has a value and counts apart %v, want %v", name, state, c.want)
		}
		if want := apartQuery("gw"); asked != want {
			t.Errorf("%s: asked %q, want %q", name, asked, want)
		}
	}
}

// What the queries answer is tested by promtool (hack/check-gateway-monitoring.sh), so the file it reads must hold the queries that are asked.
func TestTheQueriesOfTheRateAreTheTestedOnes(t *testing.T) {
	tests, err := os.ReadFile("../../config/prometheus/gateway_rules_test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for name, query := range map[string]string{"requestRate": rateQuery("gw", "team-a"), "countedApart": apartQuery("gw")} {
		if want := "expr: &" + name + " '" + query + "'\n"; !strings.Contains(string(tests), want) {
			t.Errorf("gateway_rules_test.yaml does not hold %s", want)
		}
	}
}
