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

// Package releasesteps decides, from a record on the candidate object, when a release may take more traffic, must stop or may go back.
package releasesteps

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

const (
	// WeightAnnotation carries the candidate's share of its model's requests as "<percent>/<artifact digest>/<epoch>".
	// The gateway applies it, and the driver writes it in the same update as the record.
	WeightAnnotation = "platform.lkhun9311.github.io/traffic-weight"
	// RecordAnnotation carries the State as JSON.
	RecordAnnotation = "platform.lkhun9311.github.io/release-steps"
	// OwnerLabel with OwnerValue marks an object whose release fields the admission policy holds for the release identity.
	// A release runs only on such objects, because on any other the weight and the record could be written by whoever may edit it.
	OwnerLabel = "platform.lkhun9311.github.io/release-owner"
	OwnerValue = "control-api"
)

// epochName is what State.Epoch writes: a release id, a dash with eight characters for the candidate object, a dot and a sequence number.
// The gateway reports each epoch it reads as a label of its counts, so a name is short and made of what a label can hold.
// The \z keeps a trailing newline out, which $ would let through.
var epochName = regexp.MustCompile(`\A[a-z0-9]([a-z0-9-]{0,47}[a-z0-9])?\.[1-9][0-9]{0,8}\z`)

// Share is one value of WeightAnnotation.
type Share struct {
	// Weight is the percent of the model's requests the backend is picked for.
	Weight int
	// Digest is ArtifactDigest of the spec the weight was given to.
	Digest string
	// Epoch names the cohort a pick made under this value belongs to.
	Epoch string
}

// String is the annotation value ParseShare reads back.
func (s Share) String() string { return fmt.Sprintf("%d/%s/%s", s.Weight, s.Digest, s.Epoch) }

// ParseShare reads an annotation value, and refuses anything it would have to guess at.
// A refused value is a weight of zero to the gateway, so a typing mistake can take traffic away and never give it.
func ParseShare(v string) (Share, bool) {
	parts := strings.Split(v, "/")
	if len(parts) != 3 || parts[1] == "" || !epochName.MatchString(parts[2]) {
		return Share{}, false
	}
	w, err := strconv.Atoi(parts[0])
	if err != nil || w < 0 || w > 100 || strconv.Itoa(w) != parts[0] {
		return Share{}, false
	}
	return Share{Weight: w, Digest: parts[1], Epoch: parts[2]}, true
}

// ArtifactDigest names what a deployment serves: the model, the image and the engine settings of its spec.
// The replica count, the admission and the routing are left out, because changing them does not change the answers.
func ArtifactDigest(spec *platformv1.InferenceDeploymentSpec) string {
	// Marshalling these three cannot fail: they hold strings, numbers and durations only.
	raw, _ := json.Marshal(struct {
		Model  platformv1.InferenceModel   `json:"model"`
		Image  string                      `json:"image"`
		Engine *platformv1.InferenceEngine `json:"engine"`
	}{spec.Model, spec.Image, spec.Engine})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}
