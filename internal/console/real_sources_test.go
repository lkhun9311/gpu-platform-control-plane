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
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

// The stand-ins of ops_test.go answer whatever they are asked, so they cannot say that a query is one its source understands.
// These two ask the real programs, and are skipped unless their address is given.

// TestTheLogStoreUnderstandsEveryQuery needs an empty VictoriaLogs of the image config/incident-logs pins.
//
// CONSOLE_TEST_LOGS_URL is its address without the access proxy, because the test writes its own lines.
func TestTheLogStoreUnderstandsEveryQuery(t *testing.T) {
	store := os.Getenv("CONSOLE_TEST_LOGS_URL")
	if store == "" {
		t.Skip("CONSOLE_TEST_LOGS_URL names no log store")
	}
	line := func(second int, entry, service, rest string) string {
		return fmt.Sprintf(`{"_time":%q,"service":%q,"namespace":"platform","request_id":"r-%s","entry_id":%q,"tenant":"team-a",%s}`+"\n",
			at(time.Duration(second)*time.Second), service, entry, entry, rest)
	}
	const finished = `"_msg":"request finished",`
	awkward := `50% (a|b) "quoted" \ back`
	lines := line(0, "cut", "gateway", finished+`"status":"200","forwarded":"true","cut_short":"upstream_aborted","duration_ms":"20"`) +
		line(1, "refused", "gateway", finished+`"status":"401","forwarded":"false","cut_short":""`) +
		line(2, "failed", "gateway", finished+`"status":"502","forwarded":"true"`) +
		line(3, "nothing", "gateway", finished+`"status":"0","forwarded":"false"`) +
		line(4, "ended", "gateway", finished+`"status":"200","forwarded":"true"`) +
		line(5, "other", "billing", finished+`"status":"200","cut_short":"upstream_aborted"`) +
		line(6, "awkward", "billing", `"_msg":"x","error":`+strconv.Quote("BEFORE "+awkward+" after"))
	res, err := http.Post(store+"/insert/jsonline?_stream_fields=service,namespace", "application/stream+json", strings.NewReader(lines))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("the lines were not stored: %v %v", res, err)
	}
	_ = res.Body.Close()
	r, _ := opsRig(t, func(c *Config) { c.Evidence.Logs = incident.Endpoint{URL: store} })
	span := "?from=" + url.QueryEscape(at(0)) + "&to=" + url.QueryEscape(at(7*time.Second))
	// The store shows a line about a second after it took it.
	var all logsAnswer
	for range 20 {
		if all = get[logsAnswer](r, opsLogs+span); len(all.Lines) == 7 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if len(all.Lines) != 7 || all.Truncated || all.Lines[0].EntryID != "awkward" || all.Lines[6].EntryID != "cut" {
		t.Fatalf("the lines are %+v", all)
	}
	count, short := 0, 0
	for _, b := range all.Buckets {
		count, short = count+b.Lines, short+b.CutShort
	}
	if count != 7 || short != 2 {
		t.Errorf("the buckets %+v count %d lines and %d cut", all.Buckets, count, short)
	}
	entries := func(a logsAnswer) []string {
		out := []string{}
		for _, l := range a.Lines {
			out = append(out, l.EntryID)
		}
		return out
	}
	for filter, want := range map[string][]string{
		"&limit=2":                           {"awkward", "other"},
		"&component=billing":                 {"awkward", "other"},
		"&component=billing&tenant=team-b":   {},
		"&requestId=r-cut":                   {"cut"},
		"&q=" + url.QueryEscape(awkward):     {"awkward"},
		"&q=" + url.QueryEscape("before 50"): {"awkward"},
		"&q=" + url.QueryEscape("quest FINI") + "&component=billing": {"other"},
		"&q=" + url.QueryEscape(`x" or *`):                           {},
		"&q=" + url.QueryEscape(`.*`):                                {},
	} {
		if a := get[logsAnswer](r, opsLogs+span+filter); a.Source.State != incident.Answered || !slices.Equal(entries(a), want) || a.Truncated != (filter == "&limit=2") {
			t.Errorf("%s found %q and %+v, want %q", filter, entries(a), a.Source, want)
		}
	}
	// The counts are those of the lines above, and an outcome nobody had is a zero the store wrote.
	var sum requestBucket
	for _, b := range get[requestsAnswer](r, opsRequests+span).Buckets {
		sum.Cut, sum.Refused, sum.Failed, sum.Ended = sum.Cut+b.Cut, sum.Refused+b.Refused, sum.Failed+b.Failed, sum.Ended+b.Ended
	}
	if sum != (requestBucket{Cut: 1, Refused: 1, Failed: 2, Ended: 1}) {
		t.Errorf("the requests are counted as %+v", sum)
	}
	// Each outcome the store is asked for is the one its line is then called by.
	for outcome, want := range map[string][]string{
		"": {"ended", "nothing", "failed", "refused", "cut"}, outcomeCut: {"cut"}, outcomeRefused: {"refused"}, outcomeFailed: {"nothing", "failed"}, outcomeEnded: {"ended"},
	} {
		a := get[requestsAnswer](r, opsRequests+span+"&outcome="+outcome)
		got := []string{}
		for _, q := range a.Requests {
			got = append(got, q.EntryID)
			if outcome != "" && q.Outcome != outcome {
				t.Errorf("the store calls %s %s and the console %s", q.EntryID, outcome, q.Outcome)
			}
		}
		if a.Source.State != incident.Answered || !slices.Equal(got, want) {
			t.Errorf("the outcome %q found %q and %+v, want %q", outcome, got, a.Source, want)
		}
	}
}

// TestPrometheusUnderstandsEveryGraph needs a Prometheus that loaded the rules of config/prometheus.
func TestPrometheusUnderstandsEveryGraph(t *testing.T) {
	prometheus := os.Getenv("CONSOLE_TEST_PROMETHEUS_URL")
	if prometheus == "" {
		t.Skip("CONSOLE_TEST_PROMETHEUS_URL names no Prometheus")
	}
	r, _ := opsRig(t, func(c *Config) { c.PrometheusURL = prometheus })
	a := get[alarmsAnswer](r, opsAlarms)
	for name := range graphs {
		if !slices.ContainsFunc(a.Alarms, func(x alarm) bool { return x.Name == name && x.Graph && x.Expr != "" }) {
			t.Errorf("Prometheus does not list %s", name)
		}
		g := get[graphAnswer2](r, "/api/v1/ops/alarms/"+name+"/graph")
		if g.Source.State != incident.Answered {
			t.Errorf("the graph of %s is %+v", name, g.Source)
		}
		t.Logf("%s: %d lines", name, len(g.Series))
		if (graphs[name].parts != nil) != (g.Parts != nil) {
			t.Errorf("the causes of %s are %+v", name, g.Parts)
		}
		if g.Parts != nil {
			if g.Parts.Source.State != incident.Answered {
				t.Errorf("the causes of %s are %+v", name, g.Parts.Source)
			}
			if partsAddUp(t, g) == 0 {
				t.Errorf("Prometheus holds no cause of %s, so nothing was compared", name)
			}
			// The line was set to the sum of its causes, so the sum is compared with what the rule recorded as well.
			record := regexp.MustCompile(`gateway:[a-z_:0-9]+`).FindString(graphs[name].lines[0].query)
			differ := "abs(sum without (outcome) (" + graphs[name].parts.query + ") - " + ruleExpr(t, record) + ") > 1e-9"
			held := "count(sum without (outcome) (" + graphs[name].parts.query + "))"
			for query, want := range map[string]int{differ: 0, held: 1} {
				res, err := http.Get(prometheus + "/api/v1/query?query=" + url.QueryEscape(query))
				if err != nil {
					t.Fatal(err)
				}
				var answer struct {
					Status string
					Data   struct{ Result []any }
				}
				err = json.NewDecoder(res.Body).Decode(&answer)
				_ = res.Body.Close()
				if err != nil || answer.Status != "success" || len(answer.Data.Result) != want {
					t.Errorf("%s answered %+v and %v, want %d results", query, answer, err, want)
				}
			}
		}
	}
}

// ruleExpr is the expression of a recorded series.
func ruleExpr(t *testing.T, record string) string {
	t.Helper()
	for _, rule := range recordingRules(t) {
		if rule.Record == record {
			return "(" + rule.Expr + ")"
		}
	}
	t.Fatalf("no rule records %q", record)
	return ""
}
