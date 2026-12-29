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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

const (
	logsToken    = "PLANTED-LOGS-TOKEN"
	billingToken = "PLANTED-BILLING-TOKEN"
	// planted stands for what an upstream could say that no browser may see.
	planted = "PLANTED-UPSTREAM-TEXT"

	opsAlarms   = "/api/v1/ops/alarms"
	opsGraph    = "/api/v1/ops/alarms/GatewayStreamLossBurnFast/graph"
	opsLogs     = "/api/v1/ops/logs"
	opsRequests = "/api/v1/ops/requests"
	opsReport   = "/api/v1/ops/requests/r1"
)

// began is when the request of these tests started; it is near now, because the ledger's marks are held against its clock.
var began = time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)

func at(d time.Duration) string { return began.Add(d).Format(time.RFC3339Nano) }

// evidence stands in for Prometheus, the log store, the trace store and billing.
type evidence struct {
	*httptest.Server
	mu   sync.Mutex
	seen []*http.Request
	// answers replaces the answer of a path that starts with its key.
	answers map[string]http.HandlerFunc
}

func says(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
}

func gatewayLine(d time.Duration, rest string) string {
	return `{"_time":"` + at(d) + `","request_id":"r1","entry_id":"e1","trace_id":"0af7651916cd43dd8448eb211c80319c","tenant":"team-a","service":"gateway","namespace":"platform",` + rest + "}\n"
}

func newEvidence(t *testing.T) *evidence {
	t.Helper()
	e := &evidence{}
	accepted := gatewayLine(0, `"_msg":"request accepted"`)
	finished := gatewayLine(2*time.Second, `"_msg":"request finished","status":"200","forwarded":"true","cut_short":"upstream_aborted","duration_ms":"2000","model":"llama"`)
	e.answers = map[string]http.HandlerFunc{
		"/select/logsql/query": func(w http.ResponseWriter, r *http.Request) {
			switch q := r.URL.Query().Get("query"); {
			case strings.Contains(q, "stats by"):
				_, _ = io.WriteString(w, `{"_time":"`+at(0)+`","lines":"2","cut":"1","refused":"0","failed":"3","ended":"4"}`+"\n")
			case strings.Contains(q, "request lines withheld"), strings.Contains(q, "level:in"):
			case strings.Contains(q, "request finished"):
				_, _ = io.WriteString(w, finished)
			default:
				_, _ = io.WriteString(w, finished+accepted)
			}
		},
		"/api/traces/":        says(`{"data":[{"spans":[{"operationName":"gateway.request","startTime":` + strconv.FormatInt(began.UnixMicro(), 10) + `,"duration":2000000}]}]}`),
		"/invoices/":          says(`{"invoice":{"windowTo":"2026-12-28T00:00:00Z","status":"RECONCILED","final":true},"line":{"outcome":"cut_short","amountUsdExact":"0.5"}}`),
		"/api/v1/rules":       says(`{"status":"success","data":{"groups":[]}}`),
		"/api/v1/query_range": says(`{"status":"success","data":{"resultType":"matrix","result":[]}}`),
	}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.seen = append(e.seen, r.Clone(context.Background()))
		e.mu.Unlock()
		for prefix, answer := range e.answers {
			if strings.HasPrefix(r.URL.Path, prefix) {
				answer(w, r)
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(e.Close)
	return e
}

// queries are what was sent as the parameter query, or "" for a request without one.
func (e *evidence) queries() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.seen))
	for _, r := range e.seen {
		out = append(out, r.URL.Query().Get("query"))
	}
	return out
}

func usageRow() string {
	return `{"entries":[{"entryId":"e1","source":"gw","tenant":"team-a","status":200,"outcome":"cut_short","cutShort":"upstream_aborted","startedAt":"` + at(0) + `","endedAt":"` + at(2*time.Second) +
		`"}],"sources":[{"source":"gw","caughtUpAt":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","gaps":[]}]}`
}

// opsRig is a console whose administrator is signed in and whose sources all answer.
func opsRig(t *testing.T, change func(*Config)) (*rig, *evidence) {
	t.Helper()
	e := newEvidence(t)
	r := newRig(t, func(c *Config) {
		c.PrometheusURL = e.URL
		c.Evidence = incident.Sources{GatewayNamespace: "platform", Logs: incident.Endpoint{URL: e.URL, Authorization: "Bearer " + logsToken},
			Traces: incident.Endpoint{URL: e.URL}, Billing: incident.Endpoint{URL: e.URL, Authorization: "Bearer " + billingToken}}
		if change != nil {
			change(c)
		}
	})
	r.api.ledger = usageRow()
	r.signIn(adminUser)
	return r, e
}

// get reads a route and requires a 200.
func get[T any](r *rig, path string) T {
	r.t.Helper()
	res, body := r.do(http.MethodGet, path, nil)
	var v T
	if err := json.Unmarshal([]byte(body), &v); res.StatusCode != http.StatusOK || err != nil {
		r.t.Fatalf("%s answered %d %s: %v", path, res.StatusCode, body, err)
	}
	return v
}

func capturedLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &out
}

// TestOnlyAnAdministratorReadsTheOperationsRoutes asks every route that exists as everyone who may not read it.
//
// Mutations that turn it red: drop the check of who.Admin in opsRead; register a route without opsRead.
func TestOnlyAnAdministratorReadsTheOperationsRoutes(t *testing.T) {
	r, e := opsRig(t, nil)
	fill := strings.NewReplacer("{name}", "GatewayStreamLossBurnFast", "{requestId}", "r1")
	paths := make([]string, 0, 5)
	for path := range r.server.opsRoutes() {
		paths = append(paths, fill.Replace(path))
	}
	if len(paths) != 5 {
		t.Fatalf("%d routes, want the 5 of the contract", len(paths))
	}
	for _, path := range paths {
		if got := r.status(path); got != http.StatusOK {
			t.Errorf("%s answered %d to an administrator", path, got)
		}
	}

	// The roles are the control API's, and what it says of each is its Caller: a tenant for those that belong to one.
	roles := map[string]map[string]any{
		"TENANT_ADMIN": {"admin": false, "tenant": "team-a", "chat": true},
		"VIEWER":       {"admin": false, "tenant": "team-a", "chat": false},
		"USAGE_READER": {"admin": false, "tenant": nil, "chat": false},
	}
	raw, err := os.ReadFile("../../services/control-api/src/main/java/io/github/lkhun9311/gpuaas/controlapi/config/Role.java")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`(?m)^    ([A-Z_]+)[,;]?$`).FindAllStringSubmatch(string(raw), -1) {
		if _, ok := roles[m[1]]; !ok && m[1] != "ADMIN" {
			t.Errorf("the control API has the role %s, which this test does not ask as", m[1])
		}
	}

	e.seen = nil
	refusedTo := func(who string, want int) {
		t.Helper()
		for _, path := range paths {
			if got := r.status(path); got != want {
				t.Errorf("%s answered %d to %s, want %d", path, got, who, want)
			}
		}
	}
	for role, as := range roles {
		r.newBrowser()
		r.signIn(tenantUser)
		r.api.as = as
		refusedTo(role, http.StatusForbidden)
		r.api.as = nil
	}
	r.newBrowser()
	r.signIn(stranger)
	refusedTo("an account without a role", http.StatusForbidden)
	r.newBrowser()
	refusedTo("nobody", http.StatusUnauthorized)
	r.newBrowser()
	r.signIn(adminUser)
	r.page = "another page's token"
	refusedTo("an administrator's cookie without its page's token", http.StatusUnauthorized)
	if len(e.seen) != 0 {
		t.Errorf("a source was asked %d times for somebody who may not read it", len(e.seen))
	}
}

// TestCredentialsReachTheirOwnSourceOnly holds that no answer and no log line carries one, and that no source gets another's.
//
// Mutations that turn it red: give the trace store the log store's header; follow a redirect with the log store's client.
func TestCredentialsReachTheirOwnSourceOnly(t *testing.T) {
	out := capturedLog(t)
	r, e := opsRig(t, nil)
	paths := []string{opsAlarms, opsGraph, opsLogs, opsRequests, opsReport}
	all := ""
	read := func() {
		for _, path := range paths {
			_, body := r.do(http.MethodGet, path, nil)
			all += body
		}
	}
	read()
	for _, req := range e.seen {
		want := map[string]string{"/select": "Bearer " + logsToken, "/invoic": "Bearer " + billingToken}[req.URL.Path[:7]]
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("%s got the header %q, want %q", req.URL.Path, got, want)
		}
	}
	// The same with every source refusing in its own words, and with one that sends the reader elsewhere.
	elsewhere := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	t.Cleanup(other.Close)
	for _, answer := range []http.HandlerFunc{
		func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, planted+r.Header.Get("Authorization"), http.StatusUnauthorized)
		},
		func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, http.StatusFound) },
	} {
		for path := range e.answers {
			e.answers[path] = answer
		}
		read()
	}
	if elsewhere != 0 {
		t.Errorf("a redirect was followed %d times", elsewhere)
	}
	for _, secret := range []string{logsToken, billingToken, planted, "eyJ"} {
		if strings.Contains(all, secret) {
			t.Errorf("an answer holds %s", secret)
		}
		if strings.Contains(out.String(), secret) {
			t.Errorf("a log line holds %s", secret)
		}
	}
}

// TestASourceThatDoesNotAnswerIsMissing asks every route with sources that are not configured, gone, refusing or talking nonsense.
//
// Mutations that turn it red: return the raw error from explainRead; answer a failed read as an empty list.
func TestASourceThatDoesNotAnswerIsMissing(t *testing.T) {
	type answer struct {
		Source  opsSource
		Sources map[string]incident.Source
		Alarms  []any
		Series  []any
		Lines   []any
		Buckets []any
		// Requests is the list, and nil on the report.
		Requests []any
	}
	broken := map[string]func(*rig, *evidence){
		"gone": func(_ *rig, e *evidence) { e.Close() },
		"refusing": func(_ *rig, e *evidence) {
			for path := range e.answers {
				e.answers[path] = func(w http.ResponseWriter, _ *http.Request) { http.Error(w, planted, http.StatusBadGateway) }
			}
		},
		"nonsense": func(_ *rig, e *evidence) {
			for path := range e.answers {
				e.answers[path] = says(planted)
			}
		},
		"another JSON": func(_ *rig, e *evidence) {
			for path := range e.answers {
				e.answers[path] = says(`{"status":"error","error":"` + planted + `","_time":["` + planted + `"],"data":"` + planted + `","invoice":"` + planted + `"}`)
			}
		},
		"too large": func(_ *rig, e *evidence) {
			for path := range e.answers {
				e.answers[path] = says(`{"data":"` + strings.Repeat("x", maxSourceAnswer) + `"}`)
			}
		},
	}
	check := func(t *testing.T, r *rig) {
		for _, path := range []string{opsAlarms, opsGraph, opsLogs, opsRequests, opsReport} {
			res, body := r.do(http.MethodGet, path, nil)
			var a answer
			if err := json.Unmarshal([]byte(body), &a); err != nil || res.StatusCode != http.StatusOK {
				t.Errorf("%s answered %d %s", path, res.StatusCode, body)
				continue
			}
			for _, leak := range []string{planted, "127.0.0.1", "dial", "invalid character"} {
				if strings.Contains(body, leak) {
					t.Errorf("%s holds %q: %s", path, leak, body)
				}
			}
			if path == opsReport {
				// The invoice of the known handling, the logs and its trace, while the ledger still answers.
				for _, name := range []string{"logs", "invoice"} {
					if a.Sources[name].State != incident.Missing {
						t.Errorf("the report calls the source %s %+v", name, a.Sources[name])
					}
				}
				continue
			}
			if a.Source.State != incident.Missing || a.Source.Detail == "" {
				t.Errorf("%s: the source is %+v", path, a.Source)
			}
			if n := len(a.Alarms) + len(a.Series) + len(a.Lines) + len(a.Buckets) + len(a.Requests); n != 0 {
				t.Errorf("%s shows %d entries of a source that did not answer", path, n)
			}
		}
	}
	t.Run("not configured", func(t *testing.T) {
		r, _ := opsRig(t, func(c *Config) { c.PrometheusURL, c.Evidence = "", incident.Sources{} })
		check(t, r)
		if a := get[answer](r, opsLogs); !strings.Contains(a.Source.Detail, "not configured") {
			t.Errorf("the reason is %q", a.Source.Detail)
		}
	})
	for name, breakIt := range broken {
		t.Run(name, func(t *testing.T) {
			r, e := opsRig(t, nil)
			breakIt(r, e)
			check(t, r)
		})
	}
	t.Run("a line without a time", func(t *testing.T) {
		r, e := opsRig(t, nil)
		e.answers["/select/logsql/query"] = says(`{"_time":"` + planted + `","_msg":"x","lines":"1","cut":"0"}`)
		for _, path := range []string{opsLogs, opsRequests} {
			if _, body := r.do(http.MethodGet, path, nil); !strings.Contains(body, `"missing"`) || strings.Contains(body, planted) {
				t.Errorf("%s answered %s", path, body)
			}
		}
	})
}

// TestAQuestionTheServerDoesNotKnowIsRefused holds the bounds and that no parameter is dropped without a word.
//
// Mutations that turn it red: raise maxRange or maxLines; use r.URL.Query() in opsParams; drop a pattern check.
func TestAQuestionTheServerDoesNotKnowIsRefused(t *testing.T) {
	r, e := opsRig(t, nil)
	week := "from=2026-12-01T00:00:00Z&to=2026-12-08T00:00:00Z"
	for _, tc := range []struct {
		path string
		want int
	}{
		{opsLogs + "?" + week + "&limit=500", http.StatusOK},
		{opsLogs + "?from=2026-12-01T00:00:00Z&to=2026-12-08T00:00:01Z", http.StatusBadRequest},
		{opsRequests + "?from=2026-12-01T00:00:00Z&to=2026-12-08T00:00:01Z", http.StatusBadRequest},
		{opsGraph + "?from=2026-12-01T00:00:00Z&to=2026-12-08T00:00:01Z", http.StatusBadRequest},
		{opsLogs + "?from=2026-12-08T00:00:00Z&to=2026-12-01T00:00:00Z", http.StatusBadRequest},
		{opsLogs + "?from=yesterday", http.StatusBadRequest},
		{opsLogs + "?to=2026-12-08", http.StatusBadRequest},
		{opsLogs + "?limit=501", http.StatusBadRequest},
		{opsLogs + "?limit=0", http.StatusBadRequest},
		{opsRequests + "?limit=501", http.StatusBadRequest},
		{opsRequests + "?outcome=" + url.QueryEscape(`cut or *`), http.StatusBadRequest},
		{opsLogs + "?query=*", http.StatusBadRequest},
		{opsLogs + "?tenant=team-a&tenant=team-b", http.StatusBadRequest},
		{opsLogs + "?tenant=team-a;x", http.StatusBadRequest},
		{opsGraph + "?query=up", http.StatusBadRequest},
		{opsAlarms + "?type=record", http.StatusBadRequest},
		{opsLogs + "?q=" + strings.Repeat("a", 201), http.StatusBadRequest},
		{opsLogs + "?q=a%0Ab", http.StatusBadRequest},
		{opsLogs + "?q=%FF", http.StatusBadRequest},
		{opsLogs + "?requestId=" + strings.Repeat("a", maxRequestID+1), http.StatusBadRequest},
		{opsReport + "?entryId=..", http.StatusBadRequest},
		{opsReport + "?entryId=" + url.QueryEscape("../../actuator/env"), http.StatusBadRequest},
		{opsReport + "?tenant=" + url.QueryEscape("../x"), http.StatusBadRequest},
		{"/api/v1/ops/requests/" + strings.Repeat("a", maxRequestID+1), http.StatusBadRequest},
		{"/api/v1/ops/requests/sha256:" + strings.Repeat("a", 64), http.StatusUnprocessableEntity},
		{"/api/v1/ops/alarms/Watchdog/graph", http.StatusNotFound},
		{"/api/v1/ops/alarms/" + url.PathEscape(`up{a="b"}`) + "/graph", http.StatusNotFound},
	} {
		e.seen = nil
		res, body := r.do(http.MethodGet, tc.path, nil)
		if res.StatusCode != tc.want {
			t.Errorf("%.120s answered %d, want %d: %.200s", tc.path, res.StatusCode, tc.want, body)
		}
		if tc.want != http.StatusOK && (len(e.seen) != 0 || !strings.Contains(body, `"code"`)) {
			t.Errorf("%.120s asked %d questions and answered %.200s", tc.path, len(e.seen), body)
		}
	}
}

// TestAFilterCannotLeaveItsQuotes sends values that try to widen the question.
//
// Mutations that turn it red: join a value into the query without quoted; leave out regexp.QuoteMeta.
func TestAFilterCannotLeaveItsQuotes(t *testing.T) {
	r, e := opsRig(t, nil)
	span := "_time:[2026-12-01T00:00:00Z, 2026-12-01T01:00:00Z) "
	ask := func(name, value string) string {
		t.Helper()
		e.seen = nil
		get[map[string]any](r, opsLogs+"?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z&"+name+"="+url.QueryEscape(value))
		q := e.queries()
		if len(q) != 2 {
			t.Fatalf("%d questions for one page of lines", len(q))
		}
		text, ok := strings.CutPrefix(strings.TrimSuffix(q[0], " | sort by (_time) desc limit 201"), span)
		if !ok || !strings.HasPrefix(q[1], span+text+" | stats by") {
			t.Fatalf("the questions are %q", q)
		}
		return text
	}
	attacks := []string{
		`"`, `\`, `\"`, `x" or *`, `x\" or tenant:*`, `" | delete`, "`", "x` or *", `'`, `x) or (*`, `.*`, `a|b`, `(?-i)A`, `[`, `$1`, `#`, `{a="b"}`,
		`x"} or {service="billing`, "\u2028", `\u0022 or *`, `\x22 or *`,
	}
	for _, v := range attacks {
		text := ask("q", v)
		// One quoted string, twice, and nothing of the value outside it.
		m := regexp.MustCompile(`^\(_msg:~("(?:[^"\\]|\\.)*") or error:~("(?:[^"\\]|\\.)*")\)$`).FindStringSubmatch(text)
		if m == nil || m[1] != m[2] {
			t.Errorf("%q left its quotes: %s", v, text)
			continue
		}
		pattern, err := strconv.Unquote(m[1])
		if err != nil {
			t.Errorf("%q is no string of the query: %v", v, err)
			continue
		}
		// The pattern finds the text itself and nothing the text would mean as a pattern.
		re, err := regexp.Compile(pattern)
		if err != nil || !re.MatchString("before "+v+" after") || re.MatchString("something else entirely") {
			t.Errorf("%q became the pattern %q (%v)", v, pattern, err)
		}
	}
	for _, v := range append(attacks, "\x00", "\n", "sha256:"+strings.Repeat("a", 63)) {
		if text := ask("requestId", v); !regexp.MustCompile(`^request_id:="sha256:[0-9a-f]{64}"$`).MatchString(text) {
			t.Errorf("the request ID %q was asked for as %s", v, text)
		}
	}
	hash := "sha256:" + strings.Repeat("a", 64)
	if text := ask("requestId", hash); !strings.HasSuffix(text, ` or request_id:="`+hash+`")`) {
		t.Errorf("a hash copied from a line was asked for as %s", text)
	}
	if text := ask("requestId", "r1") + ask("tenant", "team-a") + ask("component", "gateway"); text != `request_id:="r1"tenant:="team-a"service:="gateway"` {
		t.Errorf("plain filters were asked for as %s", text)
	}
	for _, name := range []string{"tenant", "component"} {
		for _, v := range attacks {
			if got := r.status(opsLogs + "?" + name + "=" + url.QueryEscape(v)); got != http.StatusBadRequest {
				t.Errorf("%s=%q answered %d", name, v, got)
			}
		}
	}
}

func TestAlarmsAreShownInTheOrderTheyMatter(t *testing.T) {
	r, e := opsRig(t, nil)
	e.answers["/api/v1/rules"] = says(`{"status":"success","data":{"groups":[{"rules":[
		{"type":"alerting","name":"Quiet","query":"up == 0","duration":300,"health":"ok","labels":{"severity":"warning"},"annotations":{"summary":"{{ $labels.job }}","runbook_url":"javascript:alert(1)"},"alerts":[]},
		{"type":"alerting","name":"Broken","query":"x","health":"err","lastError":"` + planted + `","alerts":[]},
		{"type":"recording","name":"a:record","query":"up","health":"ok"},
		{"type":"alerting","name":"GatewayStreamLossBurnFast","query":"y","health":"ok","labels":{"severity":"critical"},"annotations":{"summary":"{{ x }}"},"alerts":[
			{"state":"pending","activeAt":"2026-12-28T00:00:00Z","labels":{"alertname":"GatewayStreamLossBurnFast","severity":"critical","model":"a"},"annotations":{"summary":"model a"}},
			{"state":"firing","activeAt":"2026-12-28T00:00:01Z","labels":{"alertname":"GatewayStreamLossBurnFast","severity":"critical","model":"b"},"annotations":{"summary":"model b","runbook_url":"https://example.com/r#x"}}]}
	]}]}}`)
	a := get[alarmsAnswer](r, opsAlarms)
	type short struct {
		name, state, model, runbook string
		graph                       bool
	}
	got := make([]short, 0, len(a.Alarms))
	for _, x := range a.Alarms {
		got = append(got, short{x.Name, x.State, x.Labels["model"], x.Runbook, x.Graph})
	}
	want := []short{
		{"GatewayStreamLossBurnFast", "firing", "b", "https://example.com/r#x", true},
		{"GatewayStreamLossBurnFast", "pending", "a", "", true},
		{"Broken", "unknown", "", "", false}, {"Quiet", "inactive", "", "", false},
	}
	if a.Source.State != incident.Answered || !slices.Equal(got, want) {
		t.Errorf("%+v\n got %v\nwant %v", a.Source, got, want)
	}
	if x := a.Alarms[0]; x.Since == nil || x.Severity != "critical" || x.Summary != "model b" || a.Alarms[3].ForSeconds != 300 || a.Alarms[3].Since != nil {
		t.Errorf("the alarms are %+v", a.Alarms)
	}
	if _, body := r.do(http.MethodGet, opsAlarms, nil); strings.Contains(body, planted) {
		t.Error("the rule's error text reached the browser")
	}
	e.answers["/api/v1/rules"] = says(`{"status":"success","data":{"groups":[]}}`)
	if a := get[alarmsAnswer](r, opsAlarms); !strings.Contains(a.Source.Detail, "nothing is being watched") {
		t.Errorf("no rules at all is told as %+v", a.Source)
	}
	rule := `{"type":"alerting","name":"A","health":"ok"}`
	e.answers["/api/v1/rules"] = says(`{"status":"success","data":{"groups":[{"rules":[` + rule + strings.Repeat(","+rule, maxAlarms) + `]}]}}`)
	if a := get[alarmsAnswer](r, opsAlarms); len(a.Alarms) != maxAlarms || !a.Truncated {
		t.Errorf("%d alarms, truncated %t", len(a.Alarms), a.Truncated)
	}
}

// TestAGraphSaysWhereThereIsNoData holds that a gap is null and that each line has its own limit.
//
// Mutations that turn it red: give a missing point the value 0; keep NaN; give every line the first pair's limit.
func TestAGraphSaysWhereThereIsNoData(t *testing.T) {
	r, e := opsRig(t, nil)
	e.answers["/api/v1/query_range"] = func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		start, _ := strconv.ParseInt(q.Get("start"), 10, 64)
		one := func(model, first string) string {
			return fmt.Sprintf(`{"metric":{"model":%q},"values":[[%d,%q],[%d,"NaN"],[%d,"0"]]}`, model, start, first, start+60, start+180)
		}
		result := one("a", "0.5")
		if strings.Contains(q.Get("query"), "rate5m") {
			result += "," + one("b", "+Inf")
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[%s]}}`, result)
	}
	_, body := r.do(http.MethodGet, opsGraph+"?from=2026-12-01T00:00:00Z&to=2026-12-01T00:04:30Z", nil)
	points := `"points":[["2026-12-01T00:00:30Z",%s],["2026-12-01T00:01:30Z",null],["2026-12-01T00:02:30Z",null],["2026-12-01T00:03:30Z",0],["2026-12-01T00:04:30Z",null]]`
	line := func(name, model, limit, first string) string {
		return fmt.Sprintf(`{"name":%q,"labels":{"model":%q},"limit":%s,`+points+`}`, name, model, limit, first)
	}
	want := `"stepSeconds":60,"limit":null,`
	lines := `"series":[` + strings.Join([]string{
		line("5 minutes, model a", "a", "0.144", "0.5"), line("5 minutes, model b", "b", "0.144", "null"), line("1 hour", "a", "0.144", "0.5"),
		line("30 minutes", "a", "0.06", "0.5"), line("6 hours", "a", "0.06", "0.5"),
	}, ",") + "]"
	if !strings.Contains(body, want) || !strings.Contains(body, lines) {
		t.Errorf("the graph is\n%s\nwant\n%s\nand\n%s", body, want, lines)
	}
	if q := e.queries(); !slices.Contains(q, "max_over_time(gateway:stream_lost:ratio_rate5m[60s])") {
		t.Errorf("the questions are %q", q)
	}
	if a := get[graphAnswer2](r, strings.Replace(opsGraph, "Fast", "Slow", 1)); a.Limit == nil || *a.Limit != 0.01 {
		t.Errorf("one limit for every line is told as %v", a.Limit)
	}
	e.answers["/api/v1/query_range"] = func(w http.ResponseWriter, r *http.Request) {
		result := ""
		if strings.Contains(r.URL.Query().Get("query"), "rate5m") {
			result = `{"metric":{},"values":[]}`
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[%s]}}`, result)
	}
	if a := get[graphAnswer2](r, opsGraph); len(a.Series) != 1 || !strings.HasSuffix(a.Source.Detail, "for: 1 hour, 30 minutes, 6 hours") {
		t.Errorf("the windows without a value are told as %+v", a)
	}
	e.answers["/api/v1/query_range"] = says(`{"status":"success","data":{"resultType":"matrix","result":[]}}`)
	for from, step := range map[string]int64{"07T22": 60, "07T18": 60, "05T00": 600, "01T00": 1500} {
		if a := get[graphAnswer2](r, opsGraph+"?from=2026-12-"+from+":00:00Z&to=2026-12-08T00:00:00Z"); a.StepSeconds != step {
			t.Errorf("from %s a point stands for %d seconds, want %d", from, a.StepSeconds, step)
		}
	}
	a := get[graphAnswer2](r, opsGraph+"?from=2026-12-01T00:00:00Z&to=2026-12-08T00:00:00Z")
	if len(a.Series) != 0 || !strings.Contains(a.Source.Detail, "not the same as zero") {
		t.Errorf("a week without data is %+v", a)
	}
	many := make([]string, 0, maxSeries+1)
	for i := range maxSeries + 1 {
		many = append(many, fmt.Sprintf(`{"metric":{"model":"m%d"},"values":[]}`, i))
	}
	e.answers["/api/v1/query_range"] = says(`{"status":"success","data":{"resultType":"matrix","result":[` + strings.Join(many, ",") + `]}}`)
	if a := get[graphAnswer2](r, opsGraph); len(a.Series) != maxSeries || !a.Truncated {
		t.Errorf("%d lines, truncated %t", len(a.Series), a.Truncated)
	}
}

// graphAnswer2 reads what graphAnswer writes; its points are written as pairs, which point cannot read back.
type graphAnswer2 struct {
	Source      opsSource
	StepSeconds int64
	Limit       *float64
	Truncated   bool
	Series      []struct {
		Name   string
		Labels map[string]string
		Points [][2]any
	}
	Parts *struct {
		Source opsSource
		Of     string
		Series []struct {
			Cause  string
			Labels map[string]string
			Points [][2]any
		}
	}
}

// partsAddUp requires that the causes of each line add up to it wherever one of them is known, and returns how many times that is.
func partsAddUp(t *testing.T, g graphAnswer2) (times int) {
	t.Helper()
	for _, line := range g.Series {
		if line.Name != g.Parts.Of && !strings.HasPrefix(line.Name, g.Parts.Of+", ") {
			continue
		}
		for i, p := range line.Points {
			sum, known := 0.0, false
			for _, c := range g.Parts.Series {
				if v, ok := c.Points[i][1].(float64); ok && maps.Equal(c.Labels, line.Labels) {
					sum, known = sum+v, true
				}
			}
			if !known {
				continue
			}
			times++
			if total, ok := p[1].(float64); !ok || math.Abs(total-sum) > 1e-9 {
				t.Errorf("%s at %v is %v and its causes add up to %v", line.Name, p[0], p[1], sum)
			}
		}
	}
	return times
}

// TestTheCausesOfALossAddUpToIt gives two causes whose highest values are at different moments of one step.
//
// Mutations that turn it red: take each cause at its own highest value; leave the line at the recorded value; write a missing cause as zero.
func TestTheCausesOfALossAddUpToIt(t *testing.T) {
	r, e := opsRig(t, nil)
	// Long enough for a step of five minutes, which holds more than one reading of the causes.
	span := "?from=2026-11-30T14:00:00Z&to=2026-12-01T00:10:00Z"
	end := time.Date(2026, 12, 1, 0, 10, 0, 0, time.UTC).Unix()
	matrix := func(result string) string {
		return `{"status":"success","data":{"resultType":"matrix","result":[` + result + `]}}`
	}
	recorded := fmt.Sprintf(`{"metric":{"model":"m","namespace":"gw"},"values":[[%d,"0.4"],[%d,"0.3"]]}`, end-300, end)
	causes := func(w http.ResponseWriter) {
		// The first cause is highest one minute before the end and the second two minutes before, where their sum is highest.
		_, _ = io.WriteString(w, matrix(fmt.Sprintf(`{"metric":{"model":"m","namespace":"gw","outcome":"cut_after_content"},"values":[[%d,"0.10"],[%d,"0.20"]]},`+
			`{"metric":{"model":"m","namespace":"gw","outcome":"engine_error"},"values":[[%d,"0.15"],[%d,"0.01"]]}`, end-120, end-60, end-120, end-60)))
	}
	e.answers["/api/v1/query_range"] = func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query().Get("query"); strings.Contains(q, "outcome=~") {
			causes(w)
		} else {
			_, _ = io.WriteString(w, matrix(recorded))
		}
	}
	g := get[graphAnswer2](r, opsGraph+span)
	if g.Parts == nil || g.Parts.Of != "5 minutes" || len(g.Parts.Series) != 2 || partsAddUp(t, g) != 1 {
		t.Fatalf("the causes are %+v", g.Parts)
	}
	last := len(g.Series[0].Points) - 1
	if v := g.Series[0].Points[last][1]; v != 0.25 {
		t.Errorf("the line ends at %v, want the highest sum there was, 0.25", v)
	}
	// Where no cause is known, none is zero and the recorded value stays.
	if v, c := g.Series[0].Points[last-1][1], g.Parts.Series[0].Points[last-1][1]; v != 0.4 || c != nil {
		t.Errorf("without a cause the line is %v and the cause %v", v, c)
	}
	causes = func(w http.ResponseWriter) { http.Error(w, "no", http.StatusInternalServerError) }
	g = get[graphAnswer2](r, opsGraph+span)
	if g.Source.State != incident.Answered || g.Parts.Source.State != incident.Missing || len(g.Parts.Series) != 0 || g.Series[0].Points[last][1] != 0.3 {
		t.Errorf("without its causes the graph is %+v", g)
	}
	if g := get[graphAnswer2](r, strings.Replace(opsGraph, "StreamLoss", "StreamFirstContent", 1)+span); g.Parts != nil {
		t.Errorf("a value without causes has %+v", g.Parts)
	}
}

type recordingRule struct{ Record, Expr string }

// recordingRules are the series that config/prometheus/gateway_slo_rules.yaml records.
func recordingRules(t *testing.T) (out []recordingRule) {
	t.Helper()
	raw, err := os.ReadFile("../../config/prometheus/gateway_slo_rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Spec struct {
			Groups []struct {
				Rules []recordingRule `json:"rules"`
			} `json:"groups"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, group := range doc.Spec.Groups {
		for _, rule := range group.Rules {
			if rule.Record != "" {
				out = append(out, rule)
			}
		}
	}
	return out
}

// TestTheCausesAreTheRulesOwn holds the outcomes and the window of the parts to those the recorded ratio is made of.
//
// Mutations that turn it red: take an outcome out of lostOutcomes; read the parts over another window.
func TestTheCausesAreTheRulesOwn(t *testing.T) {
	outcomes := regexp.MustCompile(`outcome=~"([^"]+)"[^\[]*\[([0-9a-z]+)\]`)
	read := func(expr string) []string {
		var out []string
		for _, m := range outcomes.FindAllStringSubmatch(expr, -1) {
			names := strings.Split(m[1], "|")
			slices.Sort(names)
			out = append(out, strings.Join(names, "|")+" over "+m[2])
		}
		return out
	}
	seen := 0
	for name, g := range graphs {
		if g.parts == nil {
			continue
		}
		for _, rule := range recordingRules(t) {
			if strings.Contains(g.lines[0].query, rule.Record+"[") {
				seen++
				if got, want := read(g.parts.query), read(rule.Expr); len(want) != 2 || !slices.Equal(got, want) {
					t.Errorf("%s splits by %q and %s is made of %q", name, got, rule.Record, want)
				}
			}
		}
	}
	if seen != 2 {
		t.Errorf("%d graphs were compared, want 2", seen)
	}
}

// TestEveryGraphIsTheRuleItIsNamedAfter compares each graph with the rule files, so that the limit drawn is the limit that fires.
//
// Mutations that turn it red: change a burn, a budget, a window or a least number here or in config/prometheus.
func TestEveryGraphIsTheRuleItIsNamedAfter(t *testing.T) {
	exprs, records := map[string]string{}, map[string]bool{}
	for _, file := range []string{"gateway_slo_rules.yaml", "gateway_rules.yaml", "gpu_rules.yaml"} {
		raw, err := os.ReadFile("../../config/prometheus/" + file)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Spec struct {
				Groups []struct {
					Rules []struct{ Alert, Record, Expr string } `json:"rules"`
				} `json:"groups"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		for _, g := range doc.Spec.Groups {
			for _, rule := range g.Rules {
				records[rule.Record] = true
				exprs[rule.Alert] = strings.NewReplacer("( ", "(", " )", ")").Replace(strings.Join(strings.Fields(rule.Expr), " "))
			}
		}
	}
	if len(graphs) != 6 {
		t.Errorf("%d graphs, want 6", len(graphs))
	}
	recorded := regexp.MustCompile(`gateway:[a-z_]+:[a-z_0-9]+`)
	for name, g := range graphs {
		if want := strings.NewReplacer("( ", "(", " )", ")").Replace(g.rule); exprs[name] != want {
			t.Errorf("%s fires on\n%s\nand its graph is made for\n%s", name, exprs[name], want)
		}
		for _, line := range g.lines {
			for _, record := range recorded.FindAllString(line.query, -1) {
				if !records[record] || !strings.Contains(g.rule, record) {
					t.Errorf("%s draws %s, which the rule does not read", name, record)
				}
			}
			// The limit is one the rule compares with, as a product or as it is.
			found := false
			for _, m := range regexp.MustCompile(`> (?:\(([0-9.]+) \* ([0-9.]+)\)|([0-9.]+))`).FindAllStringSubmatch(g.rule, -1) {
				a, _ := strconv.ParseFloat(m[1]+m[3], 64)
				if b, err := strconv.ParseFloat(m[2], 64); err == nil {
					a *= b
				}
				found = found || a-line.limit < 1e-9 && line.limit-a < 1e-9
			}
			if !found {
				t.Errorf("%s draws the limit %v, which is not in %s", name, line.limit, g.rule)
			}
		}
	}
}

func TestLogLinesAndTheirCounts(t *testing.T) {
	r, e := opsRig(t, nil)
	a := get[logsAnswer](r, opsLogs+"?limit=2")
	if a.Truncated || len(a.Lines) != 2 || len(a.Buckets) != 1 || a.Buckets[0].Lines != 2 || a.Buckets[0].CutShort != 1 || a.BucketSeconds != 60 {
		t.Errorf("%+v", a)
	}
	if l := a.Lines[0]; l.Component != "gateway" || l.RequestID != "r1" || l.Tenant != "team-a" || l.EntryID != "e1" || l.Fields["cut_short"] != "upstream_aborted" || l.Fields["service"] != "" {
		t.Errorf("the line is %+v", l)
	}
	if a := get[logsAnswer](r, opsLogs+"?limit=1"); !a.Truncated || len(a.Lines) != 1 {
		t.Errorf("a list cut at its limit is %+v", a)
	}
	// A field nobody listed stays out, and an answer cut in the middle of a line loses that line only.
	stats := `{"_time":"` + at(0) + `","lines":"9","cut":"0"}` + "\n"
	long := `{"_time":"` + at(0) + `","_msg":"` + strings.Repeat("x", 1<<20) + `","service":"billing","secret":"` + planted + `"}` + "\n"
	e.answers["/select/logsql/query"] = func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("query"), "stats by") {
			_, _ = io.WriteString(w, stats)
			return
		}
		_, _ = io.WriteString(w, strings.Repeat(long, 5))
	}
	a = get[logsAnswer](r, opsLogs)
	if !a.Truncated || len(a.Lines) != 3 {
		t.Errorf("%d lines of an answer that is too large, truncated %t", len(a.Lines), a.Truncated)
	}
	if _, body := r.do(http.MethodGet, opsLogs, nil); strings.Contains(body, planted) {
		t.Error("a field nobody listed was shown")
	}
	e.answers["/select/logsql/query"] = says("")
	if a := get[logsAnswer](r, opsLogs); a.Source.State != incident.Answered || a.Source.Detail == "" || a.Lines == nil || a.Buckets == nil {
		t.Errorf("no line is told as %+v", a)
	}
}

// TestTheShownFieldsAreTheCollectors holds the list to what the collector keeps, less what has a place of its own.
func TestTheShownFieldsAreTheCollectors(t *testing.T) {
	raw, err := os.ReadFile("../../config/incident-logs/collector-config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, m := range regexp.MustCompile(`keep_keys\(attributes, \[([^\]]+)\]\)`).FindAllStringSubmatch(string(raw), -1) {
		for f := range strings.SplitSeq(m[1], ",") {
			kept[strings.Trim(f, ` "`)] = true
		}
	}
	for _, own := range []string{"service", "request_id", "tenant", "entry_id", "repeats", "withheld"} {
		if !kept[own] {
			t.Errorf("the collector does not keep %s", own)
		}
		delete(kept, own)
	}
	// The report counts by these two, and to a reader of one line they say nothing.
	for _, counted := range []string{gateway.LogWriter, gateway.LogLineNo} {
		if !kept[counted] {
			t.Errorf("the collector does not keep %s", counted)
		}
		delete(kept, counted)
	}
	for _, f := range shownFields {
		if !kept[f] {
			t.Errorf("the collector does not keep %s", f)
		}
		delete(kept, f)
	}
	if len(kept) != 0 {
		t.Errorf("the collector keeps %v, which no line shows", kept)
	}
}

func TestRequestsAreListedByHowTheyEnded(t *testing.T) {
	r, e := opsRig(t, nil)
	hash := "sha256:" + strings.Repeat("a", 64)
	line := func(entry, id, rest string) string {
		return `{"_time":"` + at(2*time.Second) + `","request_id":"` + id + `","entry_id":"` + entry + `","tenant":"team-a","service":"gateway",` + rest + "}\n"
	}
	first := line("e1", "r1", `"status":"200","forwarded":"true","cut_short":"client_gone","duration_ms":"1500","model":"llama"`)
	counts := e.answers["/select/logsql/query"]
	list := says(first + first + line("e2", hash, `"status":"401","forwarded":"false"`) +
		line("e3", "r3", `"status":"502","forwarded":"true"`) + line("e4", "r4", `"status":"0","forwarded":"true"`) + line("e5", "r5", `"status":"200","forwarded":"true"`))
	e.answers["/select/logsql/query"] = func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("query"), "stats by") {
			counts(w, r)
			return
		}
		list(w, r)
	}
	a := get[requestsAnswer](r, opsRequests)
	got := make([]string, 0, len(a.Requests))
	for _, q := range a.Requests {
		got = append(got, q.EntryID+" "+q.Outcome+" "+q.Cause+" "+strconv.FormatBool(q.Hashed))
	}
	if want := []string{"e1 cut client_gone false", "e2 refused  true", "e3 failed  false", "e4 failed  false", "e5 ended  false"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if q := a.Requests[0]; q.DurationMS == nil || *q.DurationMS != 1500 || q.StartedAt == nil || !q.StartedAt.Equal(began.Add(500*time.Millisecond)) || a.Requests[1].StartedAt != nil {
		t.Errorf("the times are %+v and %+v", q, a.Requests[1])
	}
	if !strings.Contains(a.Source.Detail, "never stored") {
		t.Errorf("what the list leaves out is told as %q", a.Source.Detail)
	}
	if a := get[requestsAnswer](r, opsRequests+"?limit=2&outcome=cut"); !a.Truncated || len(a.Requests) != 1 {
		t.Errorf("a list cut at its limit is %+v", a)
	}
	q := e.queries()
	if last := q[len(q)-2]; !strings.Contains(last, ` _msg:="request finished" service:="gateway" namespace:="platform" cut_short:* | sort by (_time) desc limit 3`) {
		t.Errorf("the question is %s", last)
	}
	// The counts are of every outcome, whichever one is listed.
	if last := q[len(q)-1]; strings.Contains(last, `"platform" cut_short:*`) || !strings.Contains(last, "count_uniq(entry_id) if (cut_short:*) as cut") {
		t.Errorf("the counts are asked for with %s", last)
	}
	if len(a.Buckets) != 1 || a.BucketSeconds != 60 || a.Buckets[0] != (requestBucket{a.Buckets[0].At, 1, 0, 3, 4}) {
		t.Errorf("the counts are %+v", a.Buckets)
	}
	e.answers["/select/logsql/query"] = says(`{"_time":"` + at(0) + `","cut":"1"}` + "\n")
	if a := get[requestsAnswer](r, opsRequests); a.Source.State != incident.Missing || len(a.Buckets) != 0 || len(a.Requests) != 0 {
		t.Errorf("a count that is missing is told as %+v", a)
	}
}

// TestTheReportIsPlatformctls runs the command itself over the same sources, so the two cannot come to say different things.
//
// Mutations that turn it red: change any field of the report on its way out; leave the tenant out of the question.
func TestTheReportIsPlatformctls(t *testing.T) {
	r, e := opsRig(t, nil)
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	command := filepath.Join(dir, "platformctl")
	if out, err := exec.Command("go", "build", "-o", command, "../../cmd/platformctl").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	person := strings.TrimPrefix(r.api.seen[len(r.api.seen)-1].Header.Get("Authorization"), "Bearer ")
	// The gateway's lines are all there, by their numbers; without that no verdict could be "not charged".
	numbered := func(lines http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.URL.Query().Get("query"), "count_uniq("+gateway.LogLineNo+")") {
				lines(w, r)
				return
			}
			_, _ = fmt.Fprintf(w, `{"pod":"gw-0","%s":"w","first":"1","last":"90","held":"90","since":"%s","until":"%s","closed":"0","asked":"%d"}`+"\n",
				gateway.LogWriter, at(-5*time.Minute), at(9*time.Minute), began.Add(10*time.Minute).UnixNano())
		}
	}
	whole := numbered(e.answers["/select/logsql/query"])
	e.answers["/select/logsql/query"] = whole
	verdicts := map[incident.Verdict]bool{}
	for name, tc := range map[string]struct {
		query  string
		args   []string
		change func()
	}{
		"everything answers":   {"", nil, func() {}},
		"one tenant and entry": {"?tenant=team-a&entryId=e1", []string{"-tenant", "team-a", "-entry-id", "e1"}, func() {}},
		"another tenant":       {"?tenant=team-b", []string{"-tenant", "team-b"}, func() {}},
		"no ledger row": {"", nil, func() {
			r.api.ledger = `{"entries":[],"sources":[]}`
		}},
		"no lines": {"", nil, func() { e.answers["/select/logsql/query"] = numbered(says("")) }},
		"a zero invoice": {"", nil, func() {
			e.answers["/invoices/"] = says(`{"invoice":{"windowTo":"2026-12-28T00:00:00Z","status":"RECONCILED","final":true},"line":{"outcome":"cut_short","amountUsdExact":"0"}}`)
		}},
	} {
		invoice := e.answers["/invoices/"]
		tc.change()
		_, body := r.do(http.MethodGet, opsReport+tc.query, nil)
		args := append([]string{"incident", "-request-id", "r1", "-format", "json", "-gateway-namespace", "platform", "-logs-url", e.URL, "-traces-url", e.URL,
			"-billing-url", e.URL, "-control-api-url", r.api.URL, "-control-api-credentials", write("person", person),
			"-logs-credentials", write("logs", logsToken), "-billing-credentials", write("billing", billingToken)}, tc.args...)
		printed, err := exec.Command(command, args...).Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var ours, theirs map[string]any
		if err := json.Unmarshal([]byte(body), &ours); err != nil {
			t.Fatalf("%s: %v in %s", name, err, body)
		}
		if err := json.Unmarshal(printed, &theirs); err != nil {
			t.Fatal(err)
		}
		if _, ok := ours["changes"]; !ok || ours["truncated"] != false {
			t.Errorf("%s: the report has no changes, or was cut: %s", name, body)
		}
		delete(ours, "changes")
		delete(ours, "truncated")
		a, _ := json.MarshalIndent(ours, "", " ")
		b, _ := json.MarshalIndent(theirs, "", " ")
		if !bytes.Equal(a, b) {
			t.Errorf("%s: the console says\n%s\nand platformctl\n%s", name, a, b)
		}
		var report incident.Report
		_ = json.Unmarshal(printed, &report)
		verdicts[report.Verdict] = true
		r.api.ledger, e.answers["/select/logsql/query"], e.answers["/invoices/"] = usageRow(), whole, invoice
	}
	// Equal reports that all say "unknown" would prove little.
	if !verdicts[incident.Charged] || !verdicts[incident.NotCharged] || !verdicts[incident.Unknown] {
		t.Errorf("the cases gave only the verdicts %v", verdicts)
	}
}

// TestChangesBeforeARequest holds which entries are shown, and that a log that could not be read far enough never looks empty.
//
// Mutations that turn it red: leave out the changes while it ran; read one page only; answer a log that ends too early as empty.
func TestChangesBeforeARequest(t *testing.T) {
	r, _ := opsRig(t, nil)
	entry := func(id int64, d time.Duration) map[string]any {
		return map[string]any{"id": id, "at": at(d), "actor": "ops", "actorRole": "ADMIN", "action": "release.outcome", "tenantId": nil, "targetType": "deployment",
			"targetId": "llama", "detail": "{}"}
	}
	pages := []map[string]any{
		{"entries": []any{entry(9, time.Minute), entry(8, time.Second)}, "next": 8},
		{"entries": []any{entry(7, -59*time.Minute), entry(6, -61*time.Minute)}, "next": 6},
		{"entries": []any{entry(5, -2*time.Hour)}, "next": nil},
	}
	asked := []string{}
	r.api.audit = func(q url.Values) any {
		asked = append(asked, q.Get("before"))
		return pages[min(len(asked)-1, len(pages)-1)]
	}
	c := get[reportAnswer](r, opsReport).Changes
	ids := make([]int64, 0, len(c.Entries))
	for _, x := range c.Entries {
		ids = append(ids, x.ID)
	}
	if !slices.Equal(ids, []int64{8, 7}) || c.Source.State != incident.Answered || c.Truncated || !slices.Equal(asked, []string{"", "8", "6"}) {
		t.Errorf("the changes are %+v after the pages %q", c, asked)
	}
	if !c.From.Equal(began.Add(-time.Hour)) || !c.To.Equal(began.Add(2*time.Second)) {
		t.Errorf("the changes are from %v to %v", c.From, c.To)
	}

	// The person's own token asked, and nothing else.
	last := r.api.seen[len(r.api.seen)-1]
	if last.URL.Path != auditPath || !strings.HasPrefix(last.Header.Get("Authorization"), "Bearer eyJ") {
		t.Errorf("the last question was %s with %.20s", last.URL, last.Header.Get("Authorization"))
	}

	for name, tc := range map[string]struct {
		audit     func(url.Values) any
		state     incident.State
		truncated bool
	}{
		"nothing changed":      {func(url.Values) any { return map[string]any{"entries": []any{}, "next": nil} }, incident.Answered, false},
		"newer entries only":   {func(url.Values) any { return map[string]any{"entries": []any{entry(9, time.Minute)}, "next": 9} }, incident.Missing, false},
		"more than is read":    {func(url.Values) any { return map[string]any{"entries": []any{entry(9, -time.Minute)}, "next": 9} }, incident.Answered, true},
		"an answer of another": {func(url.Values) any { return map[string]any{"error": planted} }, incident.Missing, false},
	} {
		r.api.audit = tc.audit
		c := get[reportAnswer](r, opsReport).Changes
		if c.Source.State != tc.state || c.Truncated != tc.truncated {
			t.Errorf("%s: %+v", name, c)
		}
	}
	// A request nobody knows has no hour before it.
	r, e := opsRig(t, nil)
	r.api.ledger, e.answers["/select/logsql/query"] = `{"entries":[],"sources":[]}`, says("")
	if c := get[reportAnswer](r, opsReport).Changes; c.Source.State != incident.Missing || c.From != nil {
		t.Errorf("the changes before an unknown request are %+v", c)
	}
}

// TestAnyRequestIDCanBeAskedFor holds that an ID, which any client may choose, arrives as it was sent.
func TestAnyRequestIDCanBeAskedFor(t *testing.T) {
	r, e := opsRig(t, nil)
	for _, id := range []string{"a/b", "../../auth/session", "a%2Fb", "a?tenant=x", "a#b", `" or *`, "한글", "a b"} {
		e.seen = nil
		if a := get[reportAnswer](r, "/api/v1/ops/requests/"+url.PathEscape(id)); a.RequestID != id {
			t.Errorf("%q was asked for as %q", id, a.RequestID)
		}
		for _, q := range e.queries() {
			if strings.HasPrefix(q, "request_id") && !regexp.MustCompile(`^request_id:="sha256:[0-9a-f]{64}"`).MatchString(q) {
				t.Errorf("%q became the question %s", id, q)
			}
		}
	}
}

// TestOnlySoManyInvestigationsRunAtOnce holds the bound, and that a refused one frees nothing it did not take.
//
// Mutation that turns it red: leave the slot out of opsRead.
func TestOnlySoManyInvestigationsRunAtOnce(t *testing.T) {
	r, _ := opsRig(t, nil)
	for range maxInvestigations {
		r.server.investigations <- struct{}{}
	}
	for range 2 {
		res, body := r.do(http.MethodGet, opsReport, nil)
		if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") == "" || !strings.Contains(body, `"busy"`) {
			t.Fatalf("one too many answered %d %s", res.StatusCode, body)
		}
	}
	if got := r.status(opsLogs); got != http.StatusOK {
		t.Errorf("the log screen answered %d beside running investigations", got)
	}
	<-r.server.investigations
	for range 2 {
		if got := r.status(opsReport); got != http.StatusOK {
			t.Errorf("a free slot answered %d", got)
		}
	}
	for range maxOpsReads {
		r.server.opsReads <- struct{}{}
	}
	if got := r.status(opsLogs); got != http.StatusTooManyRequests {
		t.Errorf("one read too many answered %d", got)
	}
}

func TestALongTimelineLosesItsSpansFirst(t *testing.T) {
	events := make([]incident.Event, 0, maxTimeline+10)
	for i := range maxTimeline + 9 {
		events = append(events, incident.Event{EntryID: strconv.Itoa(i), Source: "trace"})
	}
	events = append(events, incident.Event{EntryID: "end", Source: `log "gateway"`})
	got, cut := shorten(events)
	if !cut || len(got) != maxTimeline || got[len(got)-1].EntryID != "end" || got[0].EntryID != "0" {
		t.Errorf("%d events, cut %t, the last %+v", len(got), cut, got[len(got)-1])
	}
	if got, cut := shorten(events[:maxTimeline]); cut || len(got) != maxTimeline {
		t.Errorf("a timeline that fits was cut to %d", len(got))
	}
}

func TestAnEvidenceSourceMustBeSafeToAsk(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Config)
		ok     bool
	}{
		"https": {func(c *Config) {
			c.Evidence.Logs = incident.Endpoint{URL: "https://logs.example.com", Authorization: "Bearer x"}
		}, true},
		"http without a credential": {func(c *Config) { c.Evidence.Traces = incident.Endpoint{URL: "http://traces.example.com"} }, true},
		"http with a credential": {func(c *Config) {
			c.Evidence.Logs = incident.Endpoint{URL: "http://logs.example.com", Authorization: "Bearer x"}
		}, false},
		"a credential in the URL": {func(c *Config) {
			c.Evidence.Billing = incident.Endpoint{URL: "https://user:" + planted + "@billing.example.com"}
		}, false},
		"no URL": {func(c *Config) { c.Evidence.Logs = incident.Endpoint{URL: "logs.example.com:9428/" + planted} }, false},
		"http with one, as accepted": {func(c *Config) {
			c.Evidence.Logs, c.EvidencePlaintext = incident.Endpoint{URL: "http://logs.example.com", Authorization: "Bearer x"}, true
		}, true},
	} {
		c := Config{SignIn: true, ClientID: "id", ClientSecret: "secret", PublicURL: "https://console.example.com", ControlAPIURL: "https://api.example.com"}
		tc.change(&c)
		if err := c.Validate(); (err == nil) != tc.ok || err != nil && strings.Contains(err.Error(), planted) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestAFailedReadIsLoggedWithoutItsQuestion holds that a search text, which can be anybody's, is not kept in the server's log.
//
// Mutation that turns it red: log the whole error in explainRead.
func TestAFailedReadIsLoggedWithoutItsQuestion(t *testing.T) {
	out := capturedLog(t)
	r, e := opsRig(t, nil)
	e.Close()
	if a := get[logsAnswer](r, opsLogs+"?q="+planted); a.Source.State != incident.Missing {
		t.Fatalf("the source is %+v", a.Source)
	}
	if !strings.Contains(out.String(), "an operations source failed") || strings.Contains(out.String(), planted) {
		t.Errorf("the log says %s", out)
	}
}

// TestAnEndlessAnswerIsNotReadToItsEnd holds the bound on what one source can make the server read.
//
// Mutations that turn it red: read the body without a limit; take a cut answer of Prometheus for a whole one.
func TestAnEndlessAnswerIsNotReadToItsEnd(t *testing.T) {
	r, e := opsRig(t, nil)
	sent := make(chan int, 1)
	e.answers["/api/v1/rules"] = func(w http.ResponseWriter, _ *http.Request) {
		block, n := bytes.Repeat([]byte(" "), 1<<20), 0
		for n < 64<<20 {
			wrote, err := w.Write(block)
			n += wrote
			if err != nil {
				break
			}
		}
		sent <- n
	}
	a := get[alarmsAnswer](r, opsAlarms)
	if a.Source.State != incident.Missing || !strings.Contains(a.Source.Detail, "larger than") {
		t.Errorf("an answer that is too large is told as %+v", a.Source)
	}
	if n := <-sent; n >= 64<<20 {
		t.Errorf("all %d bytes were read", n)
	}
	e.answers["/api/v1/rules"] = says(`{"status":"error","data":{"groups":[]}}`)
	if a := get[alarmsAnswer](r, opsAlarms); a.Source.State != incident.Missing {
		t.Errorf("an answer Prometheus calls an error is told as %+v", a.Source)
	}
}
