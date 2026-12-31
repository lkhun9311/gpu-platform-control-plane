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

// Package releasedriver connects a release in steps to the cluster it runs in: the gateway replicas it reads, the served revision check it asks, and the loop that moves it.
package releasedriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
)

// servedAnswerLimit is far above the answer for the 64 replicas one check asks.
const servedAnswerLimit = 1 << 20

// servedAnswer is the part of the gateway's served revision answer a proof is made of.
//
// The two fields that say what the answer leaves open are pointers.
// The gateway always sends them, so an answer without one is not the gateway's, and is not read as an answer that leaves nothing open.
type servedAnswer struct {
	Namespace  string    `json:"namespace"`
	Name       string    `json:"name"`
	UID        string    `json:"uid"`
	Generation int64     `json:"generation"`
	Uncovered  *[]string `json:"uncovered"`
	Refusal    *string   `json:"refusal"`
	Replicas   []struct {
		PodUID   string `json:"podUID"`
		Draining bool   `json:"draining"`
		Answered bool   `json:"answered"`
		Artifact string `json:"artifact"`
		Revision string `json:"revision"`
	} `json:"replicas"`
}

// ServedProver asks the gateway what each replica of a deployment serves, as the tenant whose requests reach it.
//
// It asks through the gateway and not the Pods, because the gateway is what sends a request to a replica.
// So the answer covers the replicas a request can reach, and names the ways to the deployment that nobody could ask.
type ServedProver struct {
	// URL is the gateway's tenant-facing address.
	URL  string
	HTTP *http.Client
	// Key returns the gateway key of the tenant whose deployments live in the namespace.
	Key func(namespace string) (string, error)
	Now func() time.Time
}

// KeysIn reads a tenant's gateway key from the file named after its namespace in dir.
// The directory is a mounted Secret, so the driver needs no right to read Secrets.
func KeysIn(dir string) func(string) (string, error) {
	return func(namespace string) (string, error) {
		// A namespace is a DNS label, and anything else could name a file outside the directory.
		if namespace == "" || namespace != filepath.Base(namespace) || strings.HasPrefix(namespace, ".") {
			return "", fmt.Errorf("%q is not a namespace", namespace)
		}
		raw, err := os.ReadFile(filepath.Join(dir, namespace))
		if err != nil {
			return "", fmt.Errorf("no gateway key for the tenant of namespace %s: %w", namespace, err)
		}
		key := strings.TrimSpace(string(raw))
		if key == "" {
			return "", fmt.Errorf("the gateway key for the tenant of namespace %s is empty", namespace)
		}
		return key, nil
	}
}

// Prove asks once and turns the answer into a proof.
// An error is a check that did not run, and the caller then has no proof.
func (p *ServedProver) Prove(ctx context.Context, d *platformv1.InferenceDeployment) (*releasesteps.Proof, error) {
	key, err := p.Key(d.Namespace)
	if err != nil {
		return nil, err
	}
	// Stamped before the question is sent, so the proof is never taken for younger than its oldest answer.
	asked := p.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimSuffix(p.URL, "/")+"/v1/gpuaas/deployments/"+url.PathEscape(d.Name)+"/served-revision", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		// The cause can carry the address, and never the key, which is a header.
		return nil, fmt.Errorf("ask the gateway what %s/%s serves: %w", d.Namespace, d.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the gateway answered %d when asked what %s/%s serves", resp.StatusCode, d.Namespace, d.Name)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, servedAnswerLimit+1))
	if err != nil || len(raw) > servedAnswerLimit {
		return nil, errors.New("the gateway's answer could not be read whole")
	}
	var a servedAnswer
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("the gateway's answer is not a served revision: %w", err)
	}
	return proofOf(d, &a, asked), nil
}

// ArtifactOf names what one replica said it serves: the address it loaded, and the revision when the engine reports one.
//
// Both parts are the engine's own words, so the address is written with its "@" and "%" escaped.
// The first "@" of a name then always parts the two, and an address that ends like a revision is not taken for one.
func ArtifactOf(artifact, revision string) string {
	artifact = strings.NewReplacer("%", "%25", "@", "%40").Replace(artifact)
	if revision == "" {
		return artifact
	}
	return artifact + "@" + revision
}

// proofOf reads an answer as a proof of d.
//
// The artifact is the one the first replica that is staying answered with, and every replica is held to it.
// A replica that is being deleted still answers requests, so it must agree like the others, and it is not counted among those that serve.
// A replica that gave no answer counts with those that differ, because nobody knows what it serves.
// So does one that answered and named no artifact: an empty name would agree with any other empty name, whatever is loaded.
func proofOf(d *platformv1.InferenceDeployment, a *servedAnswer, asked time.Time) *releasesteps.Proof {
	p := &releasesteps.Proof{Target: releasesteps.Identity{Name: a.Name, UID: a.UID, Digest: releasesteps.ArtifactDigest(&d.Spec)}, CheckedAt: asked}
	// The answer is about the object the gateway's cache held, at the generation it held.
	// Its UID goes into the target, so the answer of a later object of the name is a proof of that object and of no other.
	// A refusal means no request reaches the replicas now, whatever they answer.
	p.Covered = a.Namespace == d.Namespace && a.Name == d.Name && a.Generation == d.Generation &&
		a.Uncovered != nil && len(*a.Uncovered) == 0 && a.Refusal != nil && *a.Refusal == ""
	found := false
	for _, r := range a.Replicas {
		if r.Answered && !r.Draining && r.Artifact != "" {
			p.Artifact, found = ArtifactOf(r.Artifact, r.Revision), true
			break
		}
	}
	// The gateway asks a Pod at each of its addresses, so a Pod is counted once however many of them answered.
	// An answer that names no Pod could be a second address of one already counted, and counts with those that differ.
	counted := map[string]bool{}
	for _, r := range a.Replicas {
		switch {
		case !found || !r.Answered || r.Artifact == "" || r.PodUID == "" || ArtifactOf(r.Artifact, r.Revision) != p.Artifact:
			p.Others++
		case !r.Draining && !counted[r.PodUID]:
			counted[r.PodUID] = true
			p.Answering++
		}
	}
	return p
}
