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
package incident

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const trace = "0af7651916cd43dd8448eb211c80319c"

// stores answers as the four real ones do for one cut request whose engine counted nothing.
func stores(t *testing.T) Sources {
	mux := http.NewServeMux()
	answer := func(path, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
	}
	id := `"request_id":"r1","entry_id":"e1","trace_id":"` + trace + `","tenant":"team-a","service":"gateway"`
	mux.HandleFunc("/select/logsql/query", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Query().Get("query"), "request_id:") {
			_, _ = w.Write([]byte(`{"_time":"2026-12-27T00:00:01Z","_msg":"engine stopped","service":"engine"}` + "\n"))
			return
		}
		accepted := `{"_time":"2026-12-27T00:00:00Z","_msg":"request accepted",` + id + "}\n"
		_, _ = w.Write([]byte(accepted + accepted + `{"_time":"2026-12-27T00:00:02Z","_msg":"request finished","status":"200","forwarded":"true","cut_short":"upstream",` + id + "}\n"))
	})
	answer("/api/traces/", `{"data":[{"spans":[{"operationName":"gateway.request","startTime":1798329600000000,"duration":2000000}]}]}`)
	answer("/api/v1/usage/requests", `{"entries":[{"entryId":"e1","tenant":"team-a","outcome":"cut_short","cutShort":"upstream",
		"startedAt":"2026-12-27T00:00:00Z","endedAt":"2026-12-27T00:00:02Z"}],"sources":[{"source":"gw","caughtUpAt":"2026-12-27T01:00:00Z",
		"gaps":[{"from":"2026-12-27T00:00:01Z","to":null,"reason":"killed"},{"from":"2020-01-01T00:00:00Z","to":"2020-01-02T00:00:00Z","reason":"old"}]}]}`)
	answer("/invoices/team-a/entries/e1", `{"invoice":{"windowTo":"2026-12-28T00:00:00Z","status":"RECONCILED","final":true},
		"line":{"outcome":"cut_short","amountUsdExact":"0.000000000000"}}`)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	e := Endpoint{URL: srv.URL}
	return Sources{Logs: e, Traces: e, Usage: e, Billing: e}
}

// TestInvestigateWithoutEachSource takes the sources away one at a time, by a dead address and by no address.
func TestInvestigateWithoutEachSource(t *testing.T) {
	r := Investigate(context.Background(), stores(t), "r1")
	if r.Verdict != NotCharged || len(r.Handlings) != 1 || !strings.Contains(r.Handlings[0].Cause, "upstream") {
		t.Fatalf("with every source: %s", r.Text())
	}
	if len(r.Gaps) != 1 || !strings.Contains(r.Gaps[0], "killed") {
		t.Errorf("gaps: %q, want the one that overlaps the request", r.Gaps)
	}
	if n := strings.Count(string(r.Text()), "request accepted"); n != 1 {
		t.Errorf("a line stored twice is printed %d times", n)
	}
	dead := httptest.NewServer(nil)
	dead.Close()
	for name, c := range map[string]struct {
		take func(*Sources) *Endpoint
		want Verdict
	}{
		"logs":    {func(s *Sources) *Endpoint { return &s.Logs }, Unknown},
		"usage":   {func(s *Sources) *Endpoint { return &s.Usage }, Unknown},
		"invoice": {func(s *Sources) *Endpoint { return &s.Billing }, Unknown},
		// A trace says nothing of money, so its loss is reported and changes no verdict.
		"trace": {func(s *Sources) *Endpoint { return &s.Traces }, NotCharged},
	} {
		for _, addr := range []string{"", dead.URL} {
			s := stores(t)
			c.take(&s).URL = addr
			r := Investigate(context.Background(), s, "r1")
			if r.Verdict != c.want {
				t.Errorf("without %s (%q): %s, want %s", name, addr, r.Verdict, c.want)
			}
			if got := r.Sources[name]; got.State != Missing || got.Reason == "" || !strings.Contains(string(r.Text()), "MISSING") {
				t.Errorf("without %s (%q) the report says %+v", name, addr, got)
			}
		}
	}
}

func TestInvestigateNothingLeft(t *testing.T) {
	r := Investigate(context.Background(), Sources{}, "r1")
	if r.Verdict != Unknown || r.Sources["logs"].State != Missing || r.Sources["usage"].State != Missing || r.Sources["invoice"].State != Missing {
		t.Fatalf("with no source: %s", r.Text())
	}
}
