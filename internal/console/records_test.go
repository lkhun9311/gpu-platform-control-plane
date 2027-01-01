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
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

// Each of these stands for one thing that a tenant's people may not see.
const (
	adminReason  = "PLANTED-ADMIN-REASON"
	adminAccount = "PLANTED-ADMIN-ACCOUNT"
	gatewayName  = "PLANTED-GATEWAY-SOURCE"
	gapName      = "PLANTED-GAP-KEY"
	recordNumber = "987654321"
	snapshotNote = "write secret: Post https://apiserver.internal/api: PLANTED-SNAPSHOT-ERROR"

	billed = "?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"
)

// recordSources stands in for the control API's records and for billing's.
type recordSources struct {
	billing    *httptest.Server
	prometheus *httptest.Server
	// answers holds the answer of each path, and seen the paths that were asked with their query.
	answers map[string]http.HandlerFunc
	seen    []string
	// mu is for the panel, which asks its sources at the same time.
	mu sync.Mutex
}

func (s *recordSources) serve(w http.ResponseWriter, r *http.Request) bool {
	answer, ok := s.answers[r.URL.Path]
	if ok {
		s.mu.Lock()
		s.seen = append(s.seen, r.URL.RequestURI())
		s.mu.Unlock()
		answer(w, r)
	}
	return ok
}

const settlementRow = `{"id":` + recordNumber + `,"tenant":"team-a","from":"2026-12-01T00:00:00Z","to":"2026-12-02T00:00:00Z","source":"` + gatewayName + `","gapKey":"` + gapName + `","uncountedRequests":null,"adjustment":0.10,"unit":"USD","reason":"` + adminReason + `","settledBy":"` + adminAccount + `","settledAt":"2026-12-03T00:00:00Z","surprise":"` + hidden + `"}`

func recordRig(t *testing.T) (*rig, *recordSources) {
	t.Helper()
	s := &recordSources{answers: map[string]http.HandlerFunc{
		tenantsPath:     says(`[{"id":"team-a","displayName":"A","createdAt":"2026-12-01T00:00:00Z","createdBy":"` + adminAccount + `","surprise":"` + hidden + `"}]`),
		keySnapshotPath: says(`{"databaseVersion":9,"publishedVersion":8,"publishedAt":"2026-12-01T00:00:00Z","lastError":"` + snapshotNote + `"}`),
		usageSourcePath: says(`[{"source":"` + gatewayName + `","configured":true,"holdsInvoices":true,"caughtUp":"2026-12-01T00:00:00Z","surprise":"` + hidden + `"}]`),
		tenantsPath + "/team-a/keys": says(`[
			{"id":"k1","tenantId":"team-a","keyPrefix":"gp_1","scopes":["chat"],"status":"revoked","createdAt":"2026-12-03T00:00:00Z","createdBy":"` + adminAccount + `","revokedAt":"2026-12-04T00:00:00Z","revokedBy":"` + adminAccount + `","version":` + recordNumber + `,"hash":"` + hidden + `"},
			{"id":"k2","tenantId":"team-a","keyPrefix":"gp_2","scopes":["chat"],"status":"active","createdAt":"2026-12-01T00:00:00Z","createdBy":"` + adminAccount + `","version":` + recordNumber + `}]`),
		tenantsPath + "/team-a/usage/gaps":        says(`[{"source":"` + gatewayName + `","key":"` + gapName + `","from":"2026-12-01T01:00:00Z","to":"2026-12-01T02:00:00Z","records":` + recordNumber + `,"reason":"` + adminReason + `"}]`),
		tenantsPath + "/team-a/usage/settlements": says("[" + settlementRow + "]"),
		tenantsPath + "/team-a/training-jobs":     says(`{"jobs":[]}`),
		tenantsPath + "/team-a/queues":            says(`{"queues":[]}`),
		tenantsPath + "/team-a/quota":             says(`{"state":"ACTIVE","gpuLimit":8,"gpusUsed":5,"usedFrom":"NAMESPACE","requestsPerMinute":60,"burst":10,"maxOutputTokens":null,"maxOpenRequests":4,"message":null}`),
		tenantsPath + "/team-a/budget":            says(`{"tenant":"team-a","monthlyUsd":500.50,"setAt":"2026-12-01T00:00:00Z","surprise":"` + hidden + `"}`),
		tenantsPath + "/team-a/usage": says(`{"tenant":"team-a","totals":{"requests":5,"inputTokens":1160,"outputTokens":90,"costUSD":1},
			"cachedInput":{"reportingRows":2,"silentRows":3,"inputTokens":160,"cachedTokens":64},"surprise":"` + hidden + `"}`),
		"/invoices/team-a/charged": says(`{"tenant":"team-a","chargedUsd":"401.20","invoices":24,"notCounted":1,"through":"2026-12-25T00:00:00Z","surprise":"` + hidden + `"}`),
		prometheusQueryPath: func(w http.ResponseWriter, r *http.Request) {
			// 85 requests came within the two minutes, and the one replica shares its count through Redis.
			now, _ := strconv.ParseFloat(r.FormValue("time"), 64)
			series := func(labels, before, last string) string {
				return fmt.Sprintf(`{"metric":{%s,"namespace":"gw","pod":"g0"},"values":[[%f,"%s"],[%f,"%s"]]}`, labels, now-120, before, now, last)
			}
			says(`{"status":"success","data":{"resultType":"matrix","result":[`+strings.Join([]string{
				series(`"__name__":"gpuaas_gateway_rate_admitted_total","tenant":"team-a"`, "900", "985"),
				series(`"__name__":"gpuaas_gateway_rate_admitted_total"`, "0", "0"),
				series(`"__name__":"gpuaas_gateway_ratelimit_redis_available"`, "1", "1"), series(`"__name__":"process_start_time_seconds"`, "1000", "1000"),
			}, ",")+`]}}`)(w, r)
		},
		"/invoices/team-a/windows": says(`{"tenant":"team-a","truncated":false,"windows":[{"windowFrom":"2026-12-01T00:00:00Z","windowTo":"2026-12-02T00:00:00Z","status":"SETTLED","final":true,"totalUsd":"1.20","totalKrw":"1680","surprise":"` + hidden + `"}]}`),
		"/invoices/team-a": says(`{"tenant":"team-a","windowFrom":"2026-12-01T00:00:00Z","windowTo":"2026-12-02T00:00:00Z","priceVersion":1,"status":"SETTLED","final":true,"requests":3,"inputTokens":4,"outputTokens":5,"amountUsdExact":"1.2","totalUsd":"1.20","totalKrw":"1680","fx":null,"vatIncluded":false,"surprise":"` + hidden + `",
			"byModel":[{"model":"m","lines":3,"inputTokens":4,"outputTokens":5,"amountUsdExact":"1.1"}],"byAccuracy":[],
			"settlements":[{"id":` + recordNumber + `,"gap":{"source":"` + gatewayName + `","key":"` + gapName + `"},"uncountedRequests":null,"adjustmentUsd":"0.1","reason":"` + adminReason + `","settledAt":"2026-12-03T00:00:00Z"}]}`),
	}}
	s.billing = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Billing answers this server's account for every tenant, so nothing here can stand in for the check.
		if r.Header.Get("Authorization") != "Bearer "+billingToken {
			t.Errorf("billing was asked as %q", r.Header.Get("Authorization"))
		}
		if !s.serve(w, r) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.billing.Close)
	s.prometheus = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.serve(w, r) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.prometheus.Close)
	r := newRig(t, func(c *Config) {
		c.PrometheusURL = s.prometheus.URL
		c.Evidence.GatewayNamespace = "gw"
		c.Evidence.Billing = incident.Endpoint{URL: s.billing.URL, Authorization: "Bearer " + billingToken}
	})
	rest := r.api.Config.Handler
	r.api.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !s.serve(w, req) {
			rest.ServeHTTP(w, req)
		}
	})
	return r, s
}

// everyRecord names each route with the query it needs, for one tenant.
func everyRecord(tenant string) map[string]string {
	of := func(rest string) string { return tenantsPath + "/" + tenant + rest }
	return map[string]string{
		tenantsPath: "", keySnapshotPath: "", usageSourcePath: "",
		of("/keys"): "", of("/usage/gaps"): billed, of("/usage/settlements"): billed, of("/invoices"): "", of("/invoices/window"): billed,
		of("/training-jobs"): "", of("/queues"): "", of("/quota"): "", of("/usage/panel"): "",
	}
}

func ofOneTenant(path string) bool { return strings.HasPrefix(path, tenantsPath+"/") }

// TestWhoReadsWhichRecord asks every route that exists as an administrator, as the tenant's own person, as another tenant's and as nobody.
//
// Mutations that turn it red: let ofTenant pass everyone; take forAdmin from the key snapshot; register a route without record.
func TestWhoReadsWhichRecord(t *testing.T) {
	r, s := recordRig(t)
	var registered, asked []string
	for path := range r.server.recordRoutes() {
		registered = append(registered, strings.Replace(path, "{tenant}", "team-a", 1))
	}
	for path := range everyRecord("team-a") {
		asked = append(asked, path)
	}
	slices.Sort(registered)
	slices.Sort(asked)
	if !slices.Equal(registered, asked) {
		t.Fatalf("the routes are %v, and this test asks %v", registered, asked)
	}
	expect := func(who, tenant string, want func(path string) int) {
		t.Helper()
		for path, query := range everyRecord(tenant) {
			if got := r.status(path + query); got != want(path) {
				t.Errorf("%s answered %d to %s, want %d", path, got, who, want(path))
			}
		}
	}
	expect("nobody", "team-a", func(string) int { return http.StatusUnauthorized })
	if len(s.seen) != 0 {
		t.Errorf("for nobody a source was asked %v", s.seen)
	}
	r.signIn(adminUser)
	expect("an administrator", "team-a", func(string) int { return http.StatusOK })
	r.newBrowser()
	r.signIn(tenantUser)
	expect("the tenant's person", "team-a", func(path string) int {
		if path == keySnapshotPath || path == usageSourcePath {
			return http.StatusForbidden
		}
		return http.StatusOK
	})
	// The control API stops this too, and billing does not.
	for path := range s.answers {
		s.answers[strings.Replace(path, "team-a", "team-b", 1)] = s.answers[path]
	}
	s.seen = nil
	expect("a person of another tenant", "team-b", func(path string) int {
		if path == tenantsPath {
			return http.StatusOK
		}
		return http.StatusForbidden
	})
	if !slices.Equal(s.seen, []string{tenantsPath}) {
		t.Errorf("for another tenant's person the sources were asked %v", s.seen)
	}
}

// TestATenantsPersonGetsNoAdministratorsWords holds what each reader's answers contain.
//
// Mutations that turn it red: keep the origin of a gap or a settlement for everyone; keep createdBy; relay the control API's answer.
func TestATenantsPersonGetsNoAdministratorsWords(t *testing.T) {
	r, _ := recordRig(t)
	read := func(subject string) string {
		r.newBrowser()
		r.signIn(subject)
		var all strings.Builder
		for path, query := range everyRecord("team-a") {
			if subject == tenantUser && !ofOneTenant(path) && path != tenantsPath {
				continue
			}
			res, body := r.do(http.MethodGet, path+query, nil)
			if res.StatusCode != http.StatusOK || strings.Contains(body, `"missing"`) {
				t.Errorf("%s answered %d %s", path, res.StatusCode, body)
			}
			all.WriteString(body)
		}
		return all.String()
	}
	tenants, admins := read(tenantUser), read(adminUser)
	for _, secret := range []string{adminReason, adminAccount, gatewayName, gapName, recordNumber} {
		if strings.Contains(tenants, secret) {
			t.Errorf("a tenant's person is told %s", secret)
		}
		if !strings.Contains(admins, secret) {
			t.Errorf("an administrator is not told %s, so its absence for a tenant shows nothing", secret)
		}
	}
	for _, body := range []string{tenants, admins} {
		if strings.Contains(body, hidden) || strings.Contains(body, "PLANTED-SNAPSHOT-ERROR") || strings.Contains(body, "apiserver.internal") {
			t.Errorf("an answer holds a field that nobody named: %s", body)
		}
	}
}

// Mutations that turn it red: drop noParams from a read; pass a repeated bound on.
func TestAnUnknownOrRepeatedParameterOfARecordIsRefused(t *testing.T) {
	r, s := recordRig(t)
	r.signIn(adminUser)
	for path, query := range everyRecord("team-a") {
		wrong := []string{"?limit=1", "?a=1&a=2"}
		if query != "" {
			wrong = []string{"", query + "&limit=1", query + "&from=2026-12-01T00:00:00Z", "?from=2026-12-01T00:00:00Z",
				"?from=yesterday&to=2026-12-02T00:00:00Z", "?from=2026-12-02T00:00:00Z&to=2026-12-01T00:00:00Z"}
		}
		for _, q := range wrong {
			if got := r.status(path + q); got != http.StatusBadRequest {
				t.Errorf("%s answered %d", path+q, got)
			}
		}
	}
	for _, path := range []string{"/api/v1/tenants/..%2fkey-snapshot/keys", "/api/v1/tenants/A/invoices", "/api/v1/tenants/a%3Fb/quota"} {
		if got := r.status(path); got != http.StatusNotFound {
			t.Errorf("%s answered %d", path, got)
		}
	}
	if len(s.seen) != 0 {
		t.Errorf("a source was asked %v", s.seen)
	}
}

// Mutation that turns it red: answer an empty list when a source failed.
func TestARecordSourceThatDoesNotAnswerIsNamed(t *testing.T) {
	r, s := recordRig(t)
	r.signIn(adminUser)
	paths := everyRecord("team-a")
	for name, answer := range map[string]http.HandlerFunc{
		"failing":      func(w http.ResponseWriter, _ *http.Request) { http.Error(w, planted, http.StatusInternalServerError) },
		"nonsense":     says(planted),
		"another JSON": says(`"` + planted + `"`),
		"too large":    says(`["` + strings.Repeat("x", maxSourceAnswer) + `"]`),
	} {
		for path := range s.answers {
			s.answers[path] = answer
		}
		for path, query := range paths {
			if strings.HasSuffix(path, "/training-jobs") || strings.HasSuffix(path, "/queues") || strings.HasSuffix(path, "/quota") ||
				strings.HasSuffix(path, "/usage/panel") {
				continue
			}
			res, body := r.do(http.MethodGet, path+query, nil)
			if strings.Contains(path, "/invoices") {
				if res.StatusCode != http.StatusOK || !strings.Contains(body, `"state":"missing"`) || !strings.Contains(body, `"billing: `) {
					t.Errorf("%s, %s: answered %d %s", path, name, res.StatusCode, body)
				}
			} else if res.StatusCode != http.StatusBadGateway || !strings.Contains(body, "control_api_missing") {
				t.Errorf("%s, %s: answered %d %s", path, name, res.StatusCode, body)
			}
			if strings.Contains(body, planted) {
				t.Errorf("%s, %s: the source's own words are told", path, name)
			}
		}
	}
	// Another tenant's invoice under this tenant's path is a wrong answer and not a bill.
	other := says(`{"tenant":"team-b","windows":[],"status":"SETTLED"}`)
	s.answers["/invoices/team-a"], s.answers["/invoices/team-a/windows"] = other, other
	for path, query := range map[string]string{tenantsPath + "/team-a/invoices": "", tenantsPath + "/team-a/invoices/window": billed} {
		if _, body := r.do(http.MethodGet, path+query, nil); !strings.Contains(body, `"missing"`) || strings.Contains(body, "SETTLED") {
			t.Errorf("%s took another tenant's answer: %s", path, body)
		}
	}
	delete(s.answers, "/invoices/team-a")
	if got := r.status(tenantsPath + "/team-a/invoices/window" + billed); got != http.StatusNotFound {
		t.Errorf("a window without an invoice answered %d", got)
	}
}

func TestWhatARecordAnswerSays(t *testing.T) {
	r, s := recordRig(t)
	r.signIn(tenantUser)
	keys := get[keyAnswer](r, tenantsPath+"/team-a/keys")
	if len(keys.Keys) != 2 || keys.Keys[0].ID != "k2" || keys.Keys[1].RevokedAt == nil {
		t.Errorf("the working key is not first: %+v", keys)
	}
	// 0.10 as a JSON number would reach the page as 0.1.
	if got := get[settlementAnswer](r, tenantsPath+"/team-a/usage/settlements"+billed).Settlements[0]; got.Adjustment != "0.10" || got.About != aboutGap {
		t.Errorf("the settlement is %+v", got)
	}
	// The control API names a tenant neither the gap nor its source, and the decision was on one all the same.
	// Mutation that turns it red: tell a gap by its key.
	path := tenantsPath + "/team-a/usage/settlements"
	s.answers[path] = says(`[{"tenant":"team-a","uncountedRequests":null,"adjustment":0.5,"unit":"USD"},{"tenant":"team-a","uncountedRequests":3,"adjustment":0,"unit":"USD"}]`)
	if got := get[settlementAnswer](r, path+billed).Settlements; len(got) != 2 || got[0].About != aboutGap || got[1].About != aboutUncounted {
		t.Errorf("the tenant's settlements are %+v", got)
	}
	if want := "/invoices/team-a?window=2026-12-01T00%3A00%3A00Z%2F2026-12-02T00%3A00%3A00Z"; r.status(tenantsPath+"/team-a/invoices/window"+billed) != http.StatusOK || !slices.Contains(s.seen, want) {
		t.Errorf("billing was asked %v", s.seen)
	}
	many := make([]json.RawMessage, maxListed+1)
	for i := range many {
		many[i] = json.RawMessage(fmt.Sprintf(`{"id":"k%d","status":"active","createdAt":"2026-12-01T00:00:00Z"}`, i))
	}
	s.answers[tenantsPath+"/team-a/keys"] = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, many) }
	if got := get[keyAnswer](r, tenantsPath+"/team-a/keys"); len(got.Keys) != maxListed || !got.Truncated {
		t.Errorf("of %d keys there are %d, cut %v", len(many), len(got.Keys), got.Truncated)
	}

	r.newBrowser()
	r.signIn(adminUser)
	if got := get[keySnapshot](r, keySnapshotPath); got.InStep || got.Problem == nil || *got.Problem != "gateway_copy_unwritable" {
		t.Errorf("the snapshot is %+v", got)
	}
}
