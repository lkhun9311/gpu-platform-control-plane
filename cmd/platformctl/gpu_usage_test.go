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
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clocktesting "k8s.io/utils/clock/testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpumeter"
)

var meterT0 = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

func meterAt(sec int) time.Time { return meterT0.Add(time.Duration(sec) * time.Second) }

// fixedNow is well after every period the tests ask about, so only the period bounds clip.
var fixedNow = clocktesting.NewFakePassiveClock(meterAt(1000))

// meterLedger writes one interval of each state across two tenants and two unattributed reasons.
func meterLedger(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpu-meter.db")
	s, err := gpumeter.Open(path, gpumeter.DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	a := gpumeter.Attribution{Tenant: "team-a"}
	b := gpumeter.Attribution{Tenant: "team-b"}
	obs := []gpumeter.Observation{
		{UID: "u1", Namespace: "ns-a", Name: "done", Attribution: a, GPUs: 2, Start: meterAt(0), End: meterAt(90), Terminal: true},
		{UID: "u2", Namespace: "ns-a", Name: "live", Attribution: a, GPUs: 1, Start: meterAt(60)},
		{UID: "u3", Namespace: "ns-b", Name: "half", Attribution: b, GPUs: 1, Start: meterAt(10), End: meterAt(10), Terminal: true},
		{UID: "u4", Namespace: "ns-b", Name: "gone", Attribution: b, GPUs: 4, Start: meterAt(20)},
		{UID: "u5", Namespace: "ns-x", Name: "free", Unattributed: gpumeter.ReasonNoPolicy,
			GPUs: 1, Start: meterAt(0), End: meterAt(1), Terminal: true},
		{UID: "u6", Namespace: "ns-s", Name: "shared", Unattributed: gpumeter.ReasonMultiplePolicies,
			GPUs: 3, Start: meterAt(5), End: meterAt(7), Terminal: true},
		{UID: "u7", Namespace: "ns-a", Name: "restarted", Attribution: a, GPUs: 1, Start: meterAt(30), End: meterAt(50),
			Terminal: true, StartIncomplete: true},
		{UID: "u8", Namespace: "ns-b", Name: "lost-end", Attribution: b, GPUs: 2, Start: meterAt(0)},
	}
	all := map[string]bool{"u1": true, "u2": true, "u3": true, "u4": true, "u5": true, "u6": true, "u7": true, "u8": true}
	ctx := context.Background()
	if _, err := s.Apply(ctx, meterAt(50), obs, all); err != nil {
		t.Fatal(err)
	}
	delete(all, "u4")
	// u2's namespace now resolves to team-b, and u8 is terminal with no final finish.
	later := []gpumeter.Observation{
		{UID: "u2", Namespace: "ns-a", Name: "live", Attribution: b, GPUs: 1, Start: meterAt(60)},
		{UID: "u8", Namespace: "ns-b", Name: "lost-end", Attribution: b, GPUs: 2, Start: meterAt(0), Terminal: true},
	}
	if _, err := s.Apply(ctx, meterAt(95), later, all); err != nil {
		t.Fatal(err)
	}
	return path
}

// The same rows print the same bytes, and every figure below is worked by hand from meterLedger.
func TestGPUUsagePrintsADeterministicTable(t *testing.T) {
	path := meterLedger(t)
	args := []string{"-ledger", path, "-from", "2026-12-10T00:00:00Z", "-to", "2026-12-10T00:02:00Z"}
	var out bytes.Buffer
	if err := gpuUsage(args, &out, fixedNow); err != nil {
		t.Fatal(err)
	}
	// team-a: exact 2 x 90 = 180; start incomplete 1 x (50 - 30) = 20; provisional 1 x (120 - 60) = 60, and u2 keeps
	// team-a with its policy change flagged.
	// team-b: exact 0 over one zero-length interval; estimate 4 x (50 - 20) = 120 gone plus 2 x (50 - 0) = 100 with
	// an unknown end, counted to the list at 50 s that last saw it running.
	// no_policy: 1 x 1; multiple_policies: 3 x 2.
	want := `GPU-seconds of nvidia.com/gpu in [2026-12-10T00:00:00Z, 2026-12-10T00:02:00Z)
last complete list of the meter: 2026-12-10T00:01:35Z
TENANT                             EXACT  OBSERVED  START_INCOMPLETE  STARTS_LOST  PROVISIONAL  OPEN  ESTIMATE_LIST_TIME  UNOBSERVED_END  END_UNKNOWN  POLICY_CHANGED
team-a                             180    1         20                1            60           1     0                   0               0            1
team-b                             0      1         0                 0            0            0     220                 1               1            0
(unattributed: multiple_policies)  6      1         0                 0            0            0     0                   0               0            0
(unattributed: no_policy)          1      1         0                 0            0            0     0                   0               0            0
` + gpuUsageNotes
	if got := out.String(); got != want {
		t.Fatalf("output\n%s\nwant\n%s", got, want)
	}
	for range 3 {
		var again bytes.Buffer
		if err := gpuUsage(args, &again, fixedNow); err != nil {
			t.Fatal(err)
		}
		if again.String() != want {
			t.Fatalf("a second run printed different bytes:\n%s", again.String())
		}
	}

	var one bytes.Buffer
	if err := gpuUsage(append(args, "-tenant", "team-b"), &one, fixedNow); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(one.String(), "team-a") || !strings.Contains(one.String(), "team-b") {
		t.Fatalf("-tenant team-b printed\n%s", one.String())
	}
}

// A period that ends in the future shows open time only up to now.
func TestGPUUsageClipsProvisionalAtNow(t *testing.T) {
	path := meterLedger(t)
	var out bytes.Buffer
	args := []string{"-ledger", path, "-from", "2026-12-10T00:00:00Z", "-to", "2026-12-11T00:00:00Z", "-tenant", "team-a"}
	if err := gpuUsage(args, &out, clocktesting.NewFakePassiveClock(meterAt(100))); err != nil {
		t.Fatal(err)
	}
	// team-a's open pod started at 60s, so 1 x (100 - 60) = 40 and not the 86,340 the period's end would give.
	if !strings.Contains(out.String(), "team-a  180    1         20                1            40           1") {
		t.Fatalf("output\n%s\nwant team-a provisional 40", out.String())
	}
}

// failingWriter refuses every write, as a full disk would.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

// A report that cannot be written fails, the empty one included, rather than exiting zero with nothing printed.
func TestGPUUsageReturnsWriteErrorsOnEveryPath(t *testing.T) {
	path := meterLedger(t)
	for _, period := range [][2]string{
		{"2026-12-10T00:00:00Z", "2026-12-10T00:02:00Z"},
		{"2026-12-09T00:00:00Z", "2026-12-10T00:00:00Z"},
	} {
		err := gpuUsage([]string{"-ledger", path, "-from", period[0], "-to", period[1]}, failingWriter{}, fixedNow)
		if err == nil || !strings.Contains(err.Error(), "no space left") {
			t.Errorf("period %v: err = %v, want the write error", period, err)
		}
	}
}

func TestGPUUsageSaysSoWhenNothingOverlaps(t *testing.T) {
	path := meterLedger(t)
	var out bytes.Buffer
	if err := gpuUsage([]string{"-ledger", path, "-from", "2026-12-09T00:00:00Z", "-to", "2026-12-10T00:00:00Z"}, &out, fixedNow); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no GPU intervals") {
		t.Fatalf("an empty period printed\n%s", out.String())
	}
}

func TestGPUUsageRefusesWhatItCannotAnswer(t *testing.T) {
	path := meterLedger(t)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no ledger flag": {[]string{"-from", "2026-12-10T00:00:00Z", "-to", "2026-12-11T00:00:00Z"}, "-ledger is required"},
		"no period":      {[]string{"-ledger", path}, "-from and -to are required"},
		"bad time":       {[]string{"-ledger", path, "-from", "yesterday", "-to", "2026-12-11T00:00:00Z"}, "-from"},
		"empty period": {[]string{"-ledger", path, "-from", "2026-12-10T00:00:00Z", "-to", "2026-12-10T00:00:00Z"},
			"is not before"},
		"year 9999": {[]string{"-ledger", path, "-from", "2026-12-10T00:00:00Z", "-to", "9999-12-31T00:00:00Z"},
			"outside the years 1677 to 2262"},
		"absent ledger": {[]string{"-ledger", filepath.Join(t.TempDir(), "none.db"),
			"-from", "2026-12-10T00:00:00Z", "-to", "2026-12-11T00:00:00Z"}, "unread ledger"},
	} {
		var out bytes.Buffer
		err := gpuUsage(tc.args, &out, fixedNow)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one containing %q", name, err, tc.want)
		}
	}
}

// PROVISIONAL runs to now on the word of the last list, so a report says when that list was and warns once it is old.
// Mutation that must turn this red: drop the stale warning from gpuUsage.
func TestGPUUsageWarnsWhenOpenPodsAreCountedPastAnOldList(t *testing.T) {
	path := meterLedger(t)
	args := []string{"-ledger", path, "-from", "2026-12-10T00:00:00Z", "-to", "2026-12-11T00:00:00Z", "-tenant", "team-a"}
	var out bytes.Buffer
	// The last list was at 95s and now is a day later.
	if err := gpuUsage(args, &out, clocktesting.NewFakePassiveClock(meterAt(86000))); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"last complete list of the meter: 2026-12-10T00:01:35Z",
		"WARNING: 1 open pod(s) are counted up to 2026-12-10T23:53:20Z, and the oldest was last listed as running 23h51m45s before that",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	// The figure itself is the design's and does not change: 1 x (86000 - 60).
	if !strings.Contains(out.String(), "85940") {
		t.Errorf("provisional changed:\n%s", out.String())
	}

	// A list five seconds old is not stale, and a period that ended before the list went stale is not warned about.
	for _, c := range []struct {
		to  string
		now int
	}{{"2026-12-11T00:00:00Z", 100}, {"2026-12-10T00:02:00Z", 86000}} {
		out.Reset()
		args := []string{"-ledger", path, "-from", "2026-12-10T00:00:00Z", "-to", c.to, "-tenant", "team-a"}
		if err := gpuUsage(args, &out, clocktesting.NewFakePassiveClock(meterAt(c.now))); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "WARNING") {
			t.Errorf("to %s now %ds warned:\n%s", c.to, c.now, out.String())
		}
	}
}

// A list can be complete for every pod but one whose status the meter cannot use, and that pod is still counted to now.
// Mutation that must turn this red: judge staleness by the ledger's last complete list.
func TestGPUUsageWarnsForAnOpenPodThatLaterListsDidNotRecord(t *testing.T) {
	path := meterLedger(t)
	s, err := gpumeter.Open(path, gpumeter.DefaultResource)
	if err != nil {
		t.Fatal(err)
	}
	// The pod is still listed, so its row stays open, and the list gives no observation of it.
	if _, err := s.Apply(context.Background(), meterAt(85990), nil, map[string]bool{"u2": true}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	var out bytes.Buffer
	args := []string{"-ledger", path, "-from", "2026-12-10T00:00:00Z", "-to", "2026-12-11T00:00:00Z", "-tenant", "team-a"}
	if err := gpuUsage(args, &out, clocktesting.NewFakePassiveClock(meterAt(86000))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "WARNING: 1 open pod(s)") {
		t.Errorf("no warning for a pod last seen a day ago:\n%s", out.String())
	}
}
