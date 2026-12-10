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
	s, err := gpumeter.Open(path)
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
	}
	all := map[string]bool{"u1": true, "u2": true, "u3": true, "u4": true, "u5": true, "u6": true}
	ctx := context.Background()
	if _, err := s.Apply(ctx, meterAt(50), obs, all); err != nil {
		t.Fatal(err)
	}
	delete(all, "u4")
	if _, err := s.Apply(ctx, meterAt(95), nil, all); err != nil {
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
	// team-a: exact 2 x 90 = 180; provisional 1 x (120 - 60) = 60.
	// team-b: exact 0 over one zero-length interval; lower bound 4 x (50 - 20) = 120.
	// no_policy: 1 x 1; multiple_policies: 3 x 2.
	want := `GPU-seconds in [2026-12-10T00:00:00Z, 2026-12-10T00:02:00Z)
TENANT                             EXACT  OBSERVED  PROVISIONAL  OPEN  LOWER_BOUND  UNOBSERVED_END
team-a                             180    1         60           1     0            0
team-b                             0      1         0            0     120          1
(unattributed: multiple_policies)  6      1         0            0     0            0
(unattributed: no_policy)          1      1         0            0     0            0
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
	if !strings.Contains(out.String(), "team-a  180    1         40           1") {
		t.Fatalf("output\n%s\nwant team-a provisional 40", out.String())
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
