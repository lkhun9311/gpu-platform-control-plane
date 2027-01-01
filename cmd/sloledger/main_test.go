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
package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/sloledger"
)

// The only request rows in the repository that fit: the gateway-ha study's Redis kill, six runs of 9000 streaming requests each.
// They are a client's rows alone, so they exercise no join; no gateway request record is committed anywhere.
const recorded = "../../hack/gateway-ha/runs/gwha-run-3d/runs"

func TestScoreOverTheRecordedRedisKillRows(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(recorded, "*.jsonl.gz"))
	if err != nil || len(files) != 6 {
		t.Fatalf("found %d row files (%v), want the six of the run", len(files), err)
	}
	total := map[string]int{}
	for _, rows := range files {
		// Counted here without the ledger: the words of the rows themselves.
		raw := gunzip(t, rows)
		completed := strings.Count(raw, `"outcome":"completed","done":true`)
		failed := strings.Count(raw, `"outcome":"http_5xx"`)
		lines := strings.Count(raw, "\n")
		if completed+failed != lines || lines != 9000 {
			t.Fatalf("%s: %d completed and %d failed of %d rows, so the file holds something this test does not count", rows, completed, failed, lines)
		}
		total["completed"] += completed
		total["failed"] += failed

		budget := filepath.Join(t.TempDir(), "budget.json")
		var out, errs bytes.Buffer
		code := run([]string{"score", "-client", rows, "-client-meta", strings.TrimSuffix(rows, ".jsonl.gz") + ".meta.json", "-budget", budget}, &out, &errs)
		if code != exitFrozen {
			t.Fatalf("%s: exit %d, want %d: %s", rows, code, exitFrozen, errs.String())
		}
		data, err := os.ReadFile(budget)
		if err != nil {
			t.Fatal(err)
		}
		b, err := sloledger.ReadBudget(data)
		if err != nil {
			t.Fatal(err)
		}
		c, first, gap, joint := b.Objectives[sloledger.Completion], b.Objectives[sloledger.FirstContent], b.Objectives[sloledger.Gap], b.Objectives[sloledger.GoodRequest]
		if c.Good != completed || c.Bad != failed || c.Unknown != 0 || c.Excluded != 0 || b.Requests != lines {
			t.Fatalf("%s: completion %+v over %d requests, and the rows hold %d completed and %d failed", rows, c, b.Requests, completed, failed)
		}
		// Every run lost more than a fifth of its requests while Redis was away, which is a spent budget whatever else is unknown.
		if c.Result != sloledger.Missed || joint.Result != sloledger.Missed || b.State != sloledger.StateSpent {
			t.Fatalf("%s: completion %s, good request %s, state %s", rows, c.Result, joint.Result, b.State)
		}
		// The client measured neither on the gateway's terms, so a completed request is unknown there and a refused one has no stream to time.
		for _, o := range []sloledger.BudgetObjective{first, gap} {
			if o.Result != sloledger.NoResult || o.Unknown != completed || o.Excluded != failed || o.Good != 0 || o.Bad != 0 {
				t.Fatalf("%s: %s is %+v, want NO RESULT with every completed request unknown", rows, o.Name, o)
			}
		}
		if joint.Bad != failed || joint.Unknown != completed {
			t.Fatalf("%s: good request %+v", rows, joint)
		}
		if !strings.Contains(out.String(), "budget state: spent, freeze true") {
			t.Fatalf("%s: the report does not end in the state:\n%s", rows, out.String())
		}
	}
	// Pinned, so a change of the committed rows or of the reader is seen here.
	if total["completed"] != 43183 || total["failed"] != 10817 {
		t.Fatalf("the six runs hold %v", total)
	}
}

func gunzip(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// record writes a gateway's request record: six streams a minute for 560 minutes, half of them cut under a 200 from minute 400 to 440.
func record(t *testing.T, torn bool) string {
	t.Helper()
	origin := int64(1_800_000_000) * int64(time.Second)
	var b strings.Builder
	n := 0
	for m := range int64(560) {
		for i := range int64(6) {
			n++
			outcome := "complete"
			if m >= 400 && m < 440 && i%2 == 0 {
				outcome = "cut_after_content"
			}
			ended := origin + m*int64(time.Minute) + (i+1)*int64(9*time.Second)
			entered := ended - int64(2*time.Second)
			fmt.Fprintf(&b, `{"ev":"arrive","requestId":"r%d","tenant":"a","arrivedUnixNanos":%d,"stream":true}`+"\n", n, entered+1)
			fmt.Fprintf(&b, `{"ev":"done","requestId":"r%d","tenant":"a","status":200,"enteredUnixNanos":%d,"firstContentUnixNanos":%d,"firstContentWaitNanos":300000000,"lastContentUnixNanos":%d,"streamEndedUnixNanos":%d,"endedUnixNanos":%d,"streamOutcome":%q,"model":"m"}`+"\n",
				n, entered, entered+300_000_000, ended-1, ended, ended, outcome)
		}
	}
	text := b.String()
	if torn {
		// The process died inside its last line, with one request still in flight.
		text += `{"ev":"arrive","requestId":"last","tenant":"a","arrivedUnixNanos":1,"stream":true}` + "\n" + `{"ev":"done","requestId":"la`
	}
	path := filepath.Join(t.TempDir(), "record.jsonl")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestScoreAndReplayFromARecordFile(t *testing.T) {
	path := record(t, false)
	var out, errs bytes.Buffer
	if code := run([]string{"score", "-gateway", path}, &out, &errs); code != exitFrozen {
		t.Fatalf("exit %d: %s", code, errs.String())
	}
	// 120 cut streams of 3360, every one of them a 200.
	if !strings.Contains(out.String(), "completion       99.0%     3240      120         0        0  3.5714% to 3.5714%     MISSED") {
		t.Fatalf("the report is\n%s", out.String())
	}
	out.Reset()
	if code := run([]string{"replay", "-namespace", "gw", "g0=" + path}, &out, &errs); code != exitOK {
		t.Fatalf("exit %d: %s", code, errs.String())
	}
	// Minutes 418, 444, 409 and 798 after the first sample, which are the times promtool agrees to in internal/sloledger for the same outage.
	want := "12 series, 2 firings\n" +
		"GatewayStreamLossBurnFast namespace=gw model=m fired=2027-01-15T14:58:00.000Z recovered=2027-01-15T15:24:00.000Z\n" +
		"GatewayStreamLossBurnSlow namespace=gw model=m fired=2027-01-15T14:49:00.000Z recovered=2027-01-15T21:18:00.000Z\n"
	if out.String() != want {
		t.Fatalf("the replay printed\n%s\nwant\n%s", out.String(), want)
	}
}

func TestExitCodesAndRefusals(t *testing.T) {
	healthy := filepath.Join(t.TempDir(), "healthy.jsonl")
	line := `{"ev":"arrive","requestId":"a","tenant":"a","arrivedUnixNanos":2,"stream":true}` + "\n" +
		`{"ev":"done","requestId":"a","tenant":"a","status":200,"enteredUnixNanos":1,"firstContentUnixNanos":5,"firstContentWaitNanos":4,"lastContentUnixNanos":5,"streamEndedUnixNanos":9,"endedUnixNanos":9,"streamOutcome":"complete","model":"m"}` + "\n"
	if err := os.WriteFile(healthy, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		args []string
		want int
		says string
	}{
		"every objective met":              {[]string{"score", "-gateway", healthy}, exitOK, "budget state: ok, freeze false"},
		"a torn record alone":              {[]string{"score", "-gateway", record(t, true)}, exitFrozen, "evidence missing: a gateway file is truncated"},
		"no record at all":                 {[]string{"score"}, exitUnusable, "needs -gateway, -client or both"},
		"a file that is not there":         {[]string{"score", "-gateway", filepath.Join(t.TempDir(), "none")}, exitUnusable, "no such file"},
		"a meta without rows":              {[]string{"score", "-client-meta", healthy}, exitUnusable, "-client-meta needs -client"},
		"a replay without a namespace":     {[]string{"replay", "g0=" + healthy}, exitUnusable, "needs -namespace"},
		"a replay of a file without a Pod": {[]string{"replay", "-namespace", "gw", healthy}, exitUnusable, "is not POD=FILE"},
		"a file the flags did not take":    {[]string{"score", "-gateway", healthy, healthy}, exitUnusable, "unexpected argument"},
		"an unknown command":               {[]string{"budget"}, exitUnusable, "unknown command"},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errs bytes.Buffer
			if code := run(c.args, &out, &errs); code != c.want || !strings.Contains(out.String()+errs.String(), c.says) {
				t.Fatalf("exit %d, want %d and %q:\n%s%s", code, c.want, c.says, out.String(), errs.String())
			}
		})
	}
}

// A step shorter than a second puts firings between seconds, and a time cut to the second would name an evaluation that never ran.
func TestAFiringTimeKeepsItsMilliseconds(t *testing.T) {
	for ms, want := range map[int64]string{1500: "1970-01-01T00:00:01.500Z", 2000: "1970-01-01T00:00:02.000Z", 61_007: "1970-01-01T00:01:01.007Z"} {
		if got := stamp(ms); got != want {
			t.Errorf("stamp(%d) is %s, want %s", ms, got, want)
		}
	}
}
