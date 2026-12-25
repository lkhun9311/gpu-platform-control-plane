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

package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/yaml"
)

// promtool feeds the streaming rules series that the test file wrote, so it cannot say whether the gateway emits them.
// These tests hold the rules to the gateway's own names, outcomes and objective.

type sloRule struct {
	Record      string            `json:"record"`
	Alert       string            `json:"alert"`
	Expr        string            `json:"expr"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

func repoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sloRules(t *testing.T) []sloRule {
	t.Helper()
	var doc struct {
		Spec struct {
			Groups []struct {
				Rules []sloRule `json:"rules"`
			} `json:"groups"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(repoFile(t, "config/prometheus/gateway_slo_rules.yaml")), &doc); err != nil {
		t.Fatal(err)
	}
	var out []sloRule
	for _, g := range doc.Spec.Groups {
		out = append(out, g.Rules...)
	}
	if len(out) == 0 {
		t.Fatal("no rules read")
	}
	return out
}

// An outcome added to the gateway and to no set would be in no objective and no alert, which reads as health.
func TestEveryStreamOutcomeIsGoodLostOrExcluded(t *testing.T) {
	good := []string{streamComplete}
	lost := []string{streamCutAfterContent, streamCutBeforeContent, streamEngineError, streamFailed}
	excluded := []string{streamRefused, streamCallerError, streamClientLeft, streamClientLeftLate, streamUnknown}
	if got := slices.Concat(good, lost, excluded); !sameSet(got, streamOutcomes) {
		t.Fatalf("the sets hold %v, the gateway counts %v", got, streamOutcomes)
	}
	selector := regexp.MustCompile(`outcome=~"([^"]+)"`)
	checked := 0
	for _, r := range sloRules(t) {
		if !strings.HasPrefix(r.Record, "gateway:stream_lost:") {
			continue
		}
		sel := selector.FindAllStringSubmatch(r.Expr, -1)
		want := [][]string{lost, slices.Concat(good, lost)}
		if strings.Contains(r.Record, ":increase") {
			want = want[:1]
		}
		if len(sel) != len(want) {
			t.Fatalf("%s selects outcomes %d times, want %d", r.Record, len(sel), len(want))
		}
		for i := range want {
			if got := strings.Split(sel[i][1], "|"); !sameSet(got, want[i]) {
				t.Errorf("%s selector %d counts %v, want %v", r.Record, i, got, want[i])
			}
		}
		checked++
	}
	if checked != 8 {
		t.Fatalf("checked %d stream_lost rules, want 8", checked)
	}
}

func sameSet(a, b []string) bool {
	a, b = slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b))
	return slices.Equal(a, b)
}

// The gateway decides client_left_late by its own constant, and the rules read a histogram edge.
// If they differ, one request can be on time in one place and late in the other.
func TestTheFirstContentObjectiveIsTheEdgeTheRulesRead(t *testing.T) {
	want := strconv.FormatFloat(streamFirstContentObjective.Seconds(), 'g', -1, 64)
	edge := regexp.MustCompile(`le="([^"]+)"`)
	checked := 0
	for _, r := range sloRules(t) {
		for _, m := range edge.FindAllStringSubmatch(r.Expr, -1) {
			if m[1] != want {
				t.Errorf("%s reads le=%q, the objective is %s s", r.Record, m[1], want)
			}
			checked++
		}
	}
	if checked != 8 {
		t.Fatalf("checked %d edges, want 8", checked)
	}
	// An edge the histogram does not have matches no series, and every late request would then vanish.
	(&streamTrace{tenant: "t"}).resolved("slo-edge")
	for _, f := range gathered(t)["gpuaas_gateway_time_to_first_content_seconds"] {
		if f == streamFirstContentObjective.Seconds() {
			return
		}
	}
	t.Fatalf("time_to_first_content_seconds has no edge at %s s", want)
}

// gathered maps each exported family to its histogram edges, which are empty for the other types.
func gathered(t *testing.T) map[string][]float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]float64{}
	for _, f := range families {
		out[f.GetName()] = nil
		for _, b := range f.GetMetric()[0].GetHistogram().GetBucket() {
			out[f.GetName()] = append(out[f.GetName()], b.GetUpperBound())
		}
	}
	return out
}

func exportsModel(t *testing.T, name, model string) bool {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if f.GetName() == name && l.GetName() == "model" && l.GetValue() == model {
					return true
				}
			}
		}
	}
	return false
}

func TestTheStreamingRulesReadSeriesTheGatewayExports(t *testing.T) {
	const model = "slo-names"
	(&streamTrace{tenant: "t"}).resolved(model)
	// Asked for by this model's own label, because another test's stream has already created the histogram.
	if !exportsModel(t, "gpuaas_gateway_time_to_first_content_seconds", model) {
		t.Error("a model with no timed stream has no first-content histogram, so its clients that gave up would be added to nothing")
	}
	admissionModeActive.WithLabelValues(string(AdmissionOff))
	exported := gathered(t)
	recorded := map[string]bool{}
	raw, derived := regexp.MustCompile(`gpuaas_gateway_[a-z_]+`), regexp.MustCompile(`gateway:[a-z_]+:[a-z_0-9]+`)
	seen := 0
	for _, r := range sloRules(t) {
		recorded[r.Record] = true
		for _, name := range raw.FindAllString(r.Expr, -1) {
			_, ok := exported[name]
			for _, suffix := range []string{"_count", "_bucket"} {
				// Only a histogram has these, so the suffix on a counter is still a name nothing exports.
				if base, cut := strings.CutSuffix(name, suffix); cut && len(exported[base]) > 0 {
					ok = true
				}
			}
			if !ok {
				t.Errorf("%s%s reads %s, which the gateway does not export", r.Record, r.Alert, name)
			}
			seen++
		}
		// Rules are listed after the ones they read, so a name not recorded yet is a misspelling.
		for _, name := range derived.FindAllString(r.Expr, -1) {
			if !recorded[name] {
				t.Errorf("%s reads %s, which no rule records", r.Alert, name)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no gateway series found in the rules")
	}
}

func TestEveryStreamingAlertLinksARunbookHeading(t *testing.T) {
	runbook := repoFile(t, "docs/runbook/OPERATOR_RUNBOOK.md")
	alerts := 0
	for _, r := range sloRules(t) {
		if r.Alert == "" {
			continue
		}
		alerts++
		if !strings.HasSuffix(r.Annotations["runbook_url"], "/docs/runbook/OPERATOR_RUNBOOK.md#"+strings.ToLower(r.Alert)) {
			t.Errorf("%s links %q", r.Alert, r.Annotations["runbook_url"])
		}
		if !strings.Contains(runbook, "\n#### "+r.Alert+"\n") {
			t.Errorf("the runbook has no heading %s", r.Alert)
		}
	}
	if alerts != 7 {
		t.Fatalf("checked %d alerts, want 7", alerts)
	}
}

// Races between a leaving client and the proxy decide these, so they are set up here and not provoked through a server.
func TestWhoEndedAnUnfinishedStream(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		name        string
		client      context.Context
		writeFailed bool
		cut, want   string
	}{
		{"a write to the client failed before its context was cancelled", context.Background(), true, cutShortUpstream, streamClientLeft},
		{"the idle bound ended it and the client left after", gone, false, cutShortIdle, streamCutBeforeContent},
		{"the in-flight lease was lost and the client left after", gone, false, cutShortLease, streamCutBeforeContent},
	} {
		tr := &streamTrace{entry: time.Now(), client: c.client}
		rec := &statusRecorder{code: http.StatusOK, writeFailed: c.writeFailed, stream: &streamTiming{active: true}}
		tr.proxied(rec, &eventTailWriter{}, c.cut)
		if tr.outcome != c.want {
			t.Errorf("%s: %s, want %s", c.name, tr.outcome, c.want)
		}
	}
	// A client that gives up while its request is held has been answered by nobody.
	held := &streamTrace{entry: time.Now().Add(-time.Minute), client: gone, tenant: "t", model: "held", status: &codeWriter{code: http.StatusServiceUnavailable}}
	held.finish()
	if held.outcome != streamClientLeftLate {
		t.Errorf("a client that left during the hold is %s, want %s", held.outcome, streamClientLeftLate)
	}
	// A handler that panics has written nothing, and its default 200 is not an answer.
	panicked := &streamTrace{entry: time.Now(), client: context.Background(), tenant: "t", model: "panicked", status: &codeWriter{code: http.StatusOK}}
	panicked.finish()
	if panicked.outcome != streamFailed {
		t.Errorf("a request the handler never answered is %s, want %s", panicked.outcome, streamFailed)
	}
}

// flakyClient is a connection that takes every write into its buffer and fails a flush once broken.
type flakyClient struct {
	*httptest.ResponseRecorder
	broken bool
}

func (f *flakyClient) FlushError() error {
	if f.broken {
		return errors.New("connection reset by peer")
	}
	return nil
}

// A write only fills net/http's buffer, so [DONE] is the client's once a flush after it succeeded and not before.
func TestDoneCountsOnceItWasFlushed(t *testing.T) {
	const content, done = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n", "data: [DONE]\n\n"
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		name string
		// breaks is the step before which the client goes away: 1 is the flush of [DONE], 2 a flush after it.
		breaks int
		want   string
	}{
		{"the flush of [DONE] failed", 1, streamClientLeft},
		{"the client left after [DONE] was flushed", 2, streamComplete},
		{"nothing failed", 3, streamComplete},
	} {
		client := &flakyClient{ResponseRecorder: httptest.NewRecorder()}
		client.Header().Set("Content-Type", "text/event-stream")
		tw := &eventTailWriter{ResponseWriter: client}
		tr := &streamTrace{entry: time.Now(), client: gone, tenant: "t", model: "flush"}
		rec := &statusRecorder{ResponseWriter: tw, code: http.StatusOK, stream: newStreamTiming(tr.entry, tr.tenant, tr.model)}
		rec.WriteHeader(http.StatusOK)
		for i, sent := range []string{content, done, ": bye\n\n"} {
			client.broken = i >= c.breaks
			if _, err := rec.Write([]byte(sent)); err != nil {
				t.Fatal(err)
			}
			rec.Flush()
		}
		tr.proxied(rec, tw, "")
		if tr.outcome != c.want {
			t.Errorf("%s: %s, want %s", c.name, tr.outcome, c.want)
		}
	}
}

// The sample must route what the rules emit, and must not carry an address.
func TestTheAlertmanagerSampleRoutesTheStreamingAlerts(t *testing.T) {
	text := repoFile(t, "config/prometheus/alertmanager_webhook_sample.yaml")
	if strings.Contains(text, "://") {
		t.Error("the sample holds an address; the receiver's must come from a mounted Secret")
	}
	var am struct {
		Route struct {
			Receiver string `json:"receiver"`
			Routes   []struct {
				Matchers []string `json:"matchers"`
				Receiver string   `json:"receiver"`
			} `json:"routes"`
		} `json:"route"`
		InhibitRules []struct {
			Equal []string `json:"equal"`
		} `json:"inhibit_rules"`
		Receivers []struct {
			Name    string `json:"name"`
			Webhook []struct {
				URLFile string `json:"url_file"`
			} `json:"webhook_configs"`
		} `json:"receivers"`
	}
	if err := yaml.Unmarshal([]byte(text), &am); err != nil {
		t.Fatal(err)
	}
	if len(am.Receivers) != 1 || len(am.Receivers[0].Webhook) != 1 || am.Receivers[0].Webhook[0].URLFile == "" {
		t.Fatalf("want one webhook receiver whose address is a file, got %+v", am.Receivers)
	}
	if am.Route.Receiver != am.Receivers[0].Name {
		t.Errorf("the default route goes to %q, which is no receiver", am.Route.Receiver)
	}
	if len(am.Route.Routes) != 1 || !slices.Equal(am.Route.Routes[0].Matchers, []string{`severity = "critical"`}) || am.Route.Routes[0].Receiver != am.Receivers[0].Name {
		t.Errorf("the page route is %+v", am.Route.Routes)
	}
	if len(am.InhibitRules) != 1 || !slices.Equal(am.InhibitRules[0].Equal, []string{"namespace", "model", "slo"}) {
		t.Errorf("a page must silence only the ticket of its own model and objective, got %+v", am.InhibitRules)
	}
	for _, r := range sloRules(t) {
		if r.Alert == "" {
			continue
		}
		if s := r.Labels["severity"]; s != "critical" && s != "warning" {
			t.Errorf("%s has severity %q, which the sample does not route by", r.Alert, s)
		}
		if strings.Contains(r.Alert, "Burn") && !strings.HasPrefix(r.Labels["slo"], "stream-") {
			t.Errorf("%s has slo %q, so the sample cannot pair its page with its ticket", r.Alert, r.Labels["slo"])
		}
	}
}
