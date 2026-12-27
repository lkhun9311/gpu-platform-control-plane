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
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/reclaimoracle"
)

// neverAsked fails the test when a refused case still reaches the scheduler.
type neverAsked struct{ t *testing.T }

func (n neverAsked) Decide(*reclaimoracle.Cluster) (reclaimoracle.Decision, error) {
	n.t.Error("the scheduler was asked about a case that has to be refused")
	return reclaimoracle.Decision{Mode: reclaimoracle.ModePreempt}, nil
}

// TestReplayRefusesFairSharingAboveNominal turns a saved case whose job borrows into one with fair sharing.
func TestReplayRefusesFairSharingAboveNominal(t *testing.T) {
	raw, err := os.ReadFile("../../hack/reclaim-oracle/cases/borrowing-order.json")
	if err != nil {
		t.Fatal(err)
	}
	var c reclaimoracle.Case
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	c.Cluster.FairSharing, c.Cluster.BorrowWithin = true, reclaimoracle.Never
	if raw, err = json.Marshal(c); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "case.json")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	err = replay(neverAsked{t}, []string{file}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "inside its queue's nominal quota") {
		t.Errorf("replay answered %v", err)
	}
}
