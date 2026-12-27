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
	"encoding/json"
	"strings"
	"testing"
)

// TestIncidentReadsTheRequestIDFromStandardInput keeps a client's own text out of the shell's command line.
//
// Mutations that turn this red: read only the first line; keep the line's end.
func TestIncidentReadsTheRequestIDFromStandardInput(t *testing.T) {
	const id = "it's $(an id) `with` \"quotes\" "
	for _, end := range []string{"", "\n", "\r\n"} {
		var out bytes.Buffer
		if err := explainIncident(&out, strings.NewReader(id+end), []string{"-request-id", "-", "-format", "json"}); err != nil {
			t.Fatal(err)
		}
		var got struct {
			RequestID string `json:"requestId"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.RequestID != id {
			t.Errorf("ended by %q the ID is %q (%v), want %q", end, got.RequestID, err, id)
		}
	}
	for _, in := range []string{"", "\n", "one\ntwo\n", "one\n\n"} {
		if err := explainIncident(&bytes.Buffer{}, strings.NewReader(in), []string{"-request-id", "-"}); err == nil {
			t.Errorf("%q was taken for a request ID", in)
		}
	}
	// A given ID never waits for the input.
	if err := explainIncident(&bytes.Buffer{}, nil, []string{"-request-id", "r1"}); err != nil {
		t.Error(err)
	}
}
