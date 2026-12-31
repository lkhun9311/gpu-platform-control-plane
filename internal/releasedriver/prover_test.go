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

package releasedriver

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
)

var asked = time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

func chat() *platformv1.InferenceDeployment {
	d := &platformv1.InferenceDeployment{Spec: platformv1.InferenceDeploymentSpec{Model: platformv1.InferenceModel{Name: "m"}, Image: "engine:1"}}
	d.Namespace, d.Name, d.UID, d.Generation = "ns", "chat", "uid-chat", 7
	return d
}

const two = `{"namespace":"ns","name":"chat","uid":"uid-chat","generation":7,"model":"m","uncovered":[],"refusal":"","replicas":[
 {"pod":"a","podUID":"uid-a","answered":true,"artifact":"stub://chat/r2","revision":"abc"},
 {"pod":"b","podUID":"uid-b","answered":true,"artifact":"stub://chat/r2","revision":"abc"}]}`

// proverFor answers every question with status and body, and records what it was asked.
func proverFor(t *testing.T, status int, body string) (*ServedProver, *http.Request) {
	t.Helper()
	got := &http.Request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*got = *r.Clone(r.Context())
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ns"), []byte("tenant-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &ServedProver{URL: srv.URL + "/", HTTP: srv.Client(), Key: KeysIn(dir), Now: func() time.Time { return asked }}, got
}

// holds says whether the proof is one of chat serving stub://chat/r2@abc from two replicas.
func holds(p *releasesteps.Proof) bool {
	d := chat()
	s := releasesteps.State{Plan: releasesteps.Plan{Steps: []releasesteps.Step{{Weight: 100, Observe: time.Minute}}, MinSamples: 1, Grace: time.Minute, ProofMaxAge: time.Minute},
		Release: "r1", Candidate: releasesteps.Identity{Name: "c", UID: "uid-c", Digest: "d"}, Stable: releasesteps.IdentityOf(d),
		StableArtifact: "stub://chat/r2@abc", StableReplicas: 2, Phase: releasesteps.PhaseFrozen, RollbackDue: true, Cause: releasesteps.ReasonErrorRate, Seq: 1, Since: asked}
	in := releasesteps.Inputs{Now: asked.Add(time.Second), Candidate: s.Candidate, StableProof: p}
	return releasesteps.Decide(s, in).Action == releasesteps.ActionRollBack
}

func TestAProofIsEveryReplicaAnsweringWithOneArtifact(t *testing.T) {
	p, got := proverFor(t, http.StatusOK, two)
	proof, err := p.Prove(t.Context(), chat())
	if err != nil {
		t.Fatal(err)
	}
	want := releasesteps.Proof{Target: releasesteps.IdentityOf(chat()), Artifact: "stub://chat/r2@abc", Answering: 2, Covered: true, CheckedAt: asked}
	if *proof != want || !holds(proof) {
		t.Errorf("proof = %+v, want %+v", *proof, want)
	}
	if got.URL.Path != "/v1/gpuaas/deployments/chat/served-revision" || got.Header.Get("Authorization") != "Bearer tenant-key" || got.Method != http.MethodGet {
		t.Errorf("asked %s %s with %q", got.Method, got.URL.Path, got.Header.Get("Authorization"))
	}
}

func TestAnAnswerThatLeavesSomethingOpenIsNoProof(t *testing.T) {
	change := func(old, new string) string {
		if !strings.Contains(two, old) {
			t.Fatalf("the answer has no %s", old)
		}
		return strings.Replace(two, old, new, 1)
	}
	for name, body := range map[string]string{
		"a replica that serves something else":       change(`"revision":"abc"},`, `"revision":"abd"},`),
		"a later replica that serves something else": change(`"revision":"abc"}]`, `"revision":"abd"}]`),
		"a replica that gave no answer":              change(`{"pod":"b","podUID":"uid-b","answered":true,"artifact":"stub://chat/r2","revision":"abc"}`, `{"pod":"b","podUID":"uid-b","answered":false,"reason":"no_answer"}`),
		"a replica short of what answered before": change(`,
 {"pod":"b","podUID":"uid-b","answered":true,"artifact":"stub://chat/r2","revision":"abc"}`, ``),
		"a replica that is on its way out":         change(`{"pod":"b","podUID":"uid-b",`, `{"pod":"b","podUID":"uid-b","draining":true,`),
		"a draining replica with another artifact": change(`{"pod":"b","podUID":"uid-b","answered":true,"artifact":"stub://chat/r2"`, `{"pod":"b","podUID":"uid-b","draining":true,"answered":true,"artifact":"stub://chat/r1"`),
		"a way to it nobody asked":                 change(`"uncovered":[]`, `"uncovered":["1 endpoint(s) were not asked"]`),
		"a gateway that refuses its requests":      change(`"refusal":""`, `"refusal":"traffic_weight_zero: no request is sent to it"`),
		"an answer that does not say what is open": change(`"uncovered":[],`, ``),
		"an answer that does not say if it serves": change(`"refusal":"",`, ``),
		"an answer with nothing open as null":      change(`"uncovered":[]`, `"uncovered":null`),
		"an older generation of the object":        change(`"generation":7`, `"generation":6`),
		"a later object of the same name":          change(`"uid":"uid-chat"`, `"uid":"uid-later"`),
		"another deployment":                       change(`"name":"chat"`, `"name":"chat-2"`),
		"another namespace":                        change(`"namespace":"ns"`, `"namespace":"other"`),
		"no replica at all":                        `{"namespace":"ns","name":"chat","uid":"uid-chat","generation":7,"uncovered":[],"refusal":"","replicas":[]}`,
	} {
		p, _ := proverFor(t, http.StatusOK, body)
		proof, err := p.Prove(t.Context(), chat())
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if holds(proof) {
			t.Errorf("%s was taken for a proof: %+v", name, *proof)
		}
	}
	// Each of these has to fall short in the count itself, whatever artifact the caller expects.
	for name, c := range map[string]struct {
		body              string
		answering, others int
	}{
		"a later replica that serves something else": {change(`"revision":"abc"}]`, `"revision":"abd"}]`), 1, 1},
		"a replica with no answer beside one that names nothing": {`{"namespace":"ns","name":"chat","uid":"uid-chat","generation":7,"uncovered":[],"refusal":"",
			"replicas":[{"pod":"a","podUID":"uid-a","answered":true},{"pod":"b","podUID":"uid-b","answered":false}]}`, 0, 2},
		"a replica that answers and names no artifact": {`{"namespace":"ns","name":"chat","uid":"uid-chat","generation":7,"uncovered":[],"refusal":"",
			"replicas":[{"pod":"a","podUID":"uid-a","answered":true}]}`, 0, 1},
		"a replica that names no artifact before one that does": {`{"namespace":"ns","name":"chat","uid":"uid-chat","generation":7,"uncovered":[],"refusal":"",
			"replicas":[{"pod":"a","podUID":"uid-a","answered":true},{"pod":"b","podUID":"uid-b","answered":true,"artifact":"x"}]}`, 1, 1},
		"one Pod asked at its two addresses": {`{"namespace":"ns","name":"chat","uid":"uid-chat","generation":7,"uncovered":[],"refusal":"",
			"replicas":[{"pod":"a","podUID":"uid-a","answered":true,"artifact":"x"},{"pod":"a","podUID":"uid-a","answered":true,"artifact":"x"}]}`, 1, 0},
		"one Pod whose two addresses answer differently": {`{"namespace":"ns","name":"chat","uid":"uid-chat","generation":7,"uncovered":[],"refusal":"",
			"replicas":[{"pod":"a","podUID":"uid-a","answered":true,"artifact":"x"},{"pod":"a","podUID":"uid-a","answered":true,"artifact":"y"}]}`, 1, 1},
		"an answer from no Pod that can be told from another": {`{"namespace":"ns","name":"chat","uid":"uid-chat","generation":7,"uncovered":[],"refusal":"",
			"replicas":[{"pod":"a","podUID":"uid-a","answered":true,"artifact":"x"},{"pod":"b","answered":true,"artifact":"x"}]}`, 1, 1},
		"an artifact whose name reads like another's revision": {`{"namespace":"ns","name":"chat","uid":"uid-chat","generation":7,"uncovered":[],"refusal":"",
			"replicas":[{"pod":"a","podUID":"uid-a","answered":true,"artifact":"model","revision":"v2"},{"pod":"b","podUID":"uid-b","answered":true,"artifact":"model@v2"}]}`, 1, 1},
		"only replicas on their way out": {`{"namespace":"ns","name":"chat","uid":"uid-chat","generation":7,"uncovered":[],"refusal":"",
			"replicas":[{"pod":"a","podUID":"uid-a","answered":true,"draining":true,"artifact":"x"}]}`, 0, 1},
	} {
		p, _ := proverFor(t, http.StatusOK, c.body)
		if proof, err := p.Prove(t.Context(), chat()); err != nil || proof.Answering != c.answering || proof.Others != c.others {
			t.Errorf("%s: %+v, %v", name, proof, err)
		}
	}
	// A draining replica that agrees is not held against the rest, and stands in for none of them.
	p, _ := proverFor(t, http.StatusOK, change(`"replicas":[`, `"replicas":[{"pod":"0","podUID":"uid-0","draining":true,"answered":true,"artifact":"stub://chat/r2","revision":"abc"},`))
	if proof, err := p.Prove(t.Context(), chat()); err != nil || proof.Answering != 2 || proof.Others != 0 || !holds(proof) {
		t.Errorf("a draining replica that agrees: %+v, %v", proof, err)
	}
}

func TestACheckThatDidNotRunGivesNoProof(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"not found":     {http.StatusNotFound, `{"error":{"code":"not_found"}}`},
		"busy":          {http.StatusTooManyRequests, two},
		"no JSON":       {http.StatusOK, "<html>"},
		"a long answer": {http.StatusOK, two + strings.Repeat(" ", servedAnswerLimit)},
	} {
		p, _ := proverFor(t, c.status, c.body)
		if proof, err := p.Prove(t.Context(), chat()); err == nil {
			t.Errorf("%s gave the proof %+v", name, proof)
		}
	}
	p, got := proverFor(t, http.StatusOK, two)
	other := chat()
	other.Namespace = "no-key"
	if _, err := p.Prove(t.Context(), other); err == nil || got.URL != nil {
		t.Errorf("a tenant with no key was asked for: %v", err)
	}
	// A name that is no namespace reads no file, also one that exists beside the keys.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "keys", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"other", "keys/ns", "keys/.hidden", "keys/sub/ns"} {
		if err := os.WriteFile(filepath.Join(root, f), []byte("a-key"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keys := KeysIn(filepath.Join(root, "keys"))
	if key, err := keys("ns"); err != nil || key != "a-key" {
		t.Fatalf("the key of ns = %q, %v", key, err)
	}
	for _, ns := range []string{"", "..", "../other", "sub/ns", ".hidden", "missing"} {
		if key, err := keys(ns); err == nil {
			t.Errorf("namespace %q read the key %q", ns, key)
		}
	}
	p.Now = func() time.Time { return asked.Add(-time.Hour) }
	if proof, _ := p.Prove(t.Context(), chat()); proof == nil || holds(proof) {
		t.Error("a proof stamped an hour ago holds")
	}
}

// What a replica serves has one name, and two that differ in either part have two.
func TestArtifactOfNamesAnArtifactAndItsRevisionApart(t *testing.T) {
	names := map[string][2]string{}
	for _, pair := range [][2]string{{"model", ""}, {"model", "v2"}, {"model@v2", ""}, {"model%40v2", ""}, {"model@", "v2"}, {"model", "@v2"}, {"model@v2", "v2"}, {"s3://b/m", "a@b"}} {
		name := ArtifactOf(pair[0], pair[1])
		if other, taken := names[name]; taken {
			t.Errorf("%q and %q are both named %q", other, pair, name)
		}
		names[name] = pair
	}
	// The usual address reads as it is written.
	if got := ArtifactOf("stub://chat/r2?tokens=2&say=x", ""); got != "stub://chat/r2?tokens=2&say=x" {
		t.Errorf("an address with neither sign = %q", got)
	}
}
