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

package releasesteps

import (
	"strings"
	"testing"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

func TestParseShareRefusesWhatItWouldHaveToGuess(t *testing.T) {
	good := Share{Weight: 25, Digest: "ab12", Epoch: "r1.3"}
	if got, ok := ParseShare(good.String()); !ok || got != good {
		t.Fatalf("ParseShare(%q) = %+v, %v", good.String(), got, ok)
	}
	for _, v := range []string{"", "25", "25/ab12", "25//r1.3", "25/ab12/", "101/ab12/r1.3", "-1/ab12/r1.3", "+5/ab12/r1.3", "05/ab12/r1.3", "2.5/ab12/r1.3", "25/ab12/r1.3/x"} {
		if got, ok := ParseShare(v); ok {
			t.Errorf("ParseShare(%q) accepted %+v", v, got)
		}
	}
}

func TestArtifactDigestFollowsWhatIsServedAndNothingElse(t *testing.T) {
	base := platformv1.InferenceDeploymentSpec{Image: "img@sha256:1", Replicas: 2,
		Model:  platformv1.InferenceModel{Name: "m", StorageURI: "s3://b/m/1"},
		Engine: &platformv1.InferenceEngine{VLLM: &platformv1.VLLMEngine{Profile: "p", ModelRevision: "r1"}}}
	want := ArtifactDigest(&base)
	same := *base.DeepCopy()
	same.Replicas = 5
	same.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyRoundRobin}
	if got := ArtifactDigest(&same); got != want {
		t.Errorf("a replica or routing change moved the digest: %s, want %s", got, want)
	}
	changes := map[string]func(*platformv1.InferenceDeploymentSpec){
		"storageUri":    func(s *platformv1.InferenceDeploymentSpec) { s.Model.StorageURI = "s3://b/m/2" },
		"manifest":      func(s *platformv1.InferenceDeploymentSpec) { s.Model.ManifestSHA256 = "ff" },
		"image":         func(s *platformv1.InferenceDeploymentSpec) { s.Image = "img@sha256:2" },
		"modelRevision": func(s *platformv1.InferenceDeploymentSpec) { s.Engine.VLLM.ModelRevision = "r2" },
		"profile":       func(s *platformv1.InferenceDeploymentSpec) { s.Engine.VLLM.Profile = "q" },
		"no engine":     func(s *platformv1.InferenceDeploymentSpec) { s.Engine = nil },
	}
	for name, change := range changes {
		c := *base.DeepCopy()
		change(&c)
		if ArtifactDigest(&c) == want {
			t.Errorf("a change of %s kept the digest", name)
		}
	}
}

// An epoch is a release id, a dot and a number, because the gateway reports every epoch it reads as a label of its counts.
func TestParseShareRefusesAnEpochTheDriverCouldNotHaveWritten(t *testing.T) {
	for _, epoch := range []string{"r1.1", "a.999999999", "0.1", strings.Repeat("a", 49) + ".7", "release-2026-12-29.12"} {
		if sh, ok := ParseShare("5/d/" + epoch); !ok || sh.Epoch != epoch {
			t.Errorf("epoch %q: refused, or read as %+v", epoch, sh)
		}
	}
	for _, epoch := range []string{"r1", "r1.", ".1", "r1.0", "r1.01", "r1.-1", "r1.1.1", "R1.1", "r_1.1", "-r1.1", "r1-.1", "r1.1 ", " r1.1",
		"r1.1\n", "r1.1x", "r1.1234567890", strings.Repeat("a", 50) + ".7", "r1.１", `r1".1`} {
		if sh, ok := ParseShare("5/d/" + epoch); ok {
			t.Errorf("epoch %q was read as %+v", epoch, sh)
		}
	}
	// What the record writes is always readable.
	s := State{Release: strings.Repeat("a", 40), Plan: Plan{Steps: []Step{{Weight: 100, Observe: 1}}}, Candidate: Identity{Digest: "d"}, Seq: 999999999}
	if sh, ok := ParseShare(s.Share().String()); !ok || sh != s.Share() {
		t.Errorf("the record's own share %q is refused", s.Share())
	}
}
