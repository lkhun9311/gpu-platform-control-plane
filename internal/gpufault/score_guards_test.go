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

package gpufault

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// staleRecord writes one stale check's record and judges it.
func staleRecord(t *testing.T, name, env string) CheckResult {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "check.env"), []byte(env), 0o644); err != nil {
		t.Fatal(err)
	}
	return judgeStaleCheck(dir, name)
}

// A fingerprint that was not read is not a fingerprint that was empty, in either stale check.
// Mutation that must turn this red: return the value and no problem from latchedFingerprint whatever the record holds.
func TestAStaleCheckDoesNotPassOnAFingerprintThatWasNeverRead(t *testing.T) {
	const fp = "GPU-a/DCGM_FI_DEV_XID_ERRORS=79"
	healthy := "during_signal_status=False\nduring_signal_reason=NoExporter\nduring_healthy_status=Unknown\nduring_taint=absent\n"
	latched := "before_latched=" + fp + "\nduring_signal_status=False\nduring_signal_reason=ScrapeFailed\n" +
		"during_healthy_status=False\nduring_taint=present\nduring_latched=" + fp + "\nzero_given=yes\nafter_taint=absent\n"
	const words = "latched_words=yes\n"
	for _, tc := range []struct {
		name, check, env, verdict, reason string
	}{
		// An archived record is read as it was: the empty value is a node with nothing latched.
		{"archived, nothing latched", "stale-healthy", healthy + "during_latched=\n", "PASS", ""},
		{"archived, latch cleared", "stale-latched", latched + "after_latched=\n", "PASS", ""},
		// A line that is absent was never a reading, with or without the words.
		{"no during line", "stale-healthy", healthy, "FAIL", "during_latched was never recorded"},
		{"no after line", "stale-latched", latched, "FAIL", "after_latched was never recorded"},
		// The runner's words.
		{"none", "stale-healthy", words + healthy + "during_latched=none\n", "PASS", ""},
		{"cleared to none", "stale-latched", words + latched + "after_latched=none\n", "PASS", ""},
		{"unreadable during", "stale-healthy", words + healthy + "during_latched=unreadable\n", "FAIL", "during_latched could not be read"},
		{"unreadable after", "stale-latched", words + latched + "after_latched=unreadable\n", "FAIL", "after_latched could not be read"},
		{"empty beside the words", "stale-healthy", words + healthy + "during_latched=\n", "FAIL", "during_latched is empty in a record that writes none"},
		{"before and during both unreadable", "stale-latched",
			words + strings.ReplaceAll(latched, fp, "unreadable") + "after_latched=none\n", "FAIL", "before_latched could not be read"},
		{"never latched", "stale-latched", words + strings.ReplaceAll(latched, fp, "none") + "after_latched=none\n", "FAIL", "the fault was never latched"},
		// What the taint and the health say is judged beside a fingerprint that was not read, not hidden by it.
		{"unreadable, taint set", "stale-healthy", words + strings.Replace(healthy, "during_taint=absent", "during_taint=present", 1) + "during_latched=unreadable\n",
			"FAIL", "stale data set a fault: taint present"},
		{"unreadable, taint gone", "stale-latched",
			words + strings.Replace(strings.Replace(latched, "during_latched="+fp, "during_latched=unreadable", 1), "during_taint=present", "during_taint=absent", 1) + "after_latched=none\n",
			"FAIL", "stale data released the fault: GPUHealthy False, taint absent"},
		{"unreadable, taint kept", "stale-latched", words + strings.Replace(latched, "after_taint=absent", "after_taint=present", 1) + "after_latched=unreadable\n",
			"FAIL", "did not clear it"},
		// A fault that stale data set is still found.
		{"set while away", "stale-healthy", words + healthy + "during_latched=" + fp + "\n", "FAIL", "stale data set a fault"},
		{"not cleared", "stale-latched", words + latched + "after_latched=" + fp + "\n", "FAIL", "did not clear it"},
	} {
		c := staleRecord(t, tc.check, tc.env)
		if reasons := strings.Join(c.Reasons, "; "); c.Verdict != tc.verdict || !strings.Contains(reasons, tc.reason) {
			t.Errorf("%s: %s %q, want %s with %q", tc.name, c.Verdict, reasons, tc.verdict, tc.reason)
		}
	}
}

// The runner writes the words the scorer reads, and says in the record that it does.
// Mutation that must turn this red: echo the annotation as it came from gf_latched_word.
func TestTheRunnerRecordsAWordForAFingerprintItCouldNotRead(t *testing.T) {
	const lib = "../../hack/lib/gpu-fault.sh"
	script := `source "$1"
gf_nh_field() { return 1; }; gf_latched_word n
gf_nh_field() { echo ""; }; gf_latched_word n
gf_nh_field() { echo "GPU-a/DCGM_FI_DEV_XID_ERRORS=79"; }; gf_latched_word n`
	out, err := exec.Command("bash", "-c", script, "bash", lib).CombinedOutput()
	if want := latchedUnreadable + "\n" + latchedNone + "\nGPU-a/DCGM_FI_DEV_XID_ERRORS=79\n"; err != nil || string(out) != want {
		t.Fatalf("gf_latched_word printed %q (err %v), want %q", out, err, want)
	}
	src, err := os.ReadFile(lib)
	if err != nil {
		t.Fatal(err)
	}
	// Every fingerprint a record carries goes through the word, and each of the two records says so.
	if n := strings.Count(string(src), `_latched=$(gf_latched_word "$GF_TARGET")"`); n != 3 {
		t.Errorf("%d of the 3 recorded fingerprints are written through gf_latched_word", n)
	}
	if strings.Contains(string(src), `_latched=$(gf_nh_field`) {
		t.Error("a record still takes the fingerprint annotation as it came")
	}
	if n := strings.Count(string(src), `echo "latched_words=yes" >>"$d/check.env"`); n != 2 {
		t.Errorf("%d of the 2 stale records say that they carry the words", n)
	}
}

// A job cannot finish before it was submitted, so such a record did not measure the time the clause bounds.
// Mutation that must turn this red: drop the took > 0 clause from judgeRecoveryCheck.
func TestRecoveryDoesNotPassAJobThatFinishedBeforeItsSubmission(t *testing.T) {
	// The fixture's job is submitted at 22:13:20.250 and finishes at 22:13:30.
	for finished, want := range map[string]string{
		"2023-11-14T22:13:30Z": "PASS",
		// The finishing second ends after the submission, so this is the truncation and not a reversal.
		"2023-11-14T22:13:20Z": "PASS",
		"2023-11-14T22:13:19Z": "FAIL",
		"2023-11-14T21:13:30Z": "FAIL",
	} {
		c := recoveryCheck(t, strings.Replace(recoveryOnCard, "t_finished=2023-11-14T22:13:30Z", "t_finished="+finished, 1), recoveryMarker)
		reasons := strings.Join(c.Reasons, "; ")
		if c.Verdict != want {
			t.Errorf("finished %s: %s %q, want %s", finished, c.Verdict, reasons, want)
		}
		if want == "FAIL" && !strings.Contains(reasons, "completion "+finished+" precedes its submission at 2023-11-14T22:13:20Z") {
			t.Errorf("finished %s: the reason %q does not name both times", finished, reasons)
		}
	}
}

// A count beyond int64 is refused like the other values no count can have, and the largest one below it is read.
// Mutation that must turn this red: drop the range check from Assess.
func TestAssessRefusesACountBeyondInt64(t *testing.T) {
	l := `{gpu="0",UUID="GPU-aaaa"}`
	assess := func(field, value string) (Assessment, error) {
		t.Helper()
		body := ""
		for _, f := range faultFields {
			v := "0"
			if f == field {
				v = value
			}
			body += f + l + " " + v + "\n"
		}
		r, err := ParseExposition([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return Assess(r)
	}
	for _, field := range []string{FieldECCDoubleBit, FieldXid} {
		for _, v := range []string{"1e19", "9223372036854775808"} {
			if a, err := assess(field, v); err == nil || !strings.Contains(err.Error(), "beyond what a 64-bit count can hold") {
				t.Errorf("%s=%s: faults %v fingerprint %q err %v, want a refusal", field, v, a.Faults, a.Fingerprint(), err)
			}
		}
	}
	// 2^63 - 1024 is the largest float64 below 2^63.
	a, err := assess(FieldECCDoubleBit, "9223372036854774784")
	if err != nil || len(a.Faults) != 1 || a.Faults[0].Value != 9223372036854774784 {
		t.Errorf("the largest count below 2^63: faults %v err %v, want it read as the fault it is", a.Faults, err)
	}
}
