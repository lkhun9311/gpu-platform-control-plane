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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The inference-extension experiment's routing check reads these lines, so each must name the request, every
// destination value it carried, and the stub's own address, and a request without the header must say so.
func TestStubRequestLogRecordsWhereEachRequestLanded(t *testing.T) {
	var buf bytes.Buffer
	p := stubProfile{tokens: 1, requestLog: &stubRequestLog{out: &buf, self: "10.0.0.7:8000"}}
	srv := httptest.NewServer(stubMux(p, newStubStats()))
	defer srv.Close()
	send := func(id string, dest ...string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"messages":[]}`))
		req.Header.Set("X-Request-Id", id)
		for _, d := range dest {
			req.Header.Add(stubDestinationHeader, d)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	send("r-1", "10.0.0.7:8000")
	send("r-2")
	send("r-3", "10.0.0.7:8000", "10.0.0.8:8000")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 lines, got %d: %q", len(lines), buf.String())
	}
	want := []stubRequestLine{
		{RequestID: "r-1", Destination: []string{"10.0.0.7:8000"}, Self: "10.0.0.7:8000"},
		{RequestID: "r-2", Destination: []string{}, Self: "10.0.0.7:8000"},
		{RequestID: "r-3", Destination: []string{"10.0.0.7:8000", "10.0.0.8:8000"}, Self: "10.0.0.7:8000"},
	}
	for i, l := range lines {
		var got map[string]stubRequestLine
		if err := json.Unmarshal([]byte(l), &got); err != nil {
			t.Fatalf("line %d is not JSON: %v", i, err)
		}
		g, ok := got[stubRequestLogKey]
		if !ok {
			t.Fatalf("line %d has no %s key: %s", i, stubRequestLogKey, l)
		}
		if g.UnixNanos == 0 {
			t.Fatalf("line %d has no time", i)
		}
		w := want[i]
		if g.RequestID != w.RequestID || g.Self != w.Self || strings.Join(g.Destination, ",") != strings.Join(w.Destination, ",") ||
			g.Destination == nil {
			t.Fatalf("line %d: got %+v, want %+v", i, g, w)
		}
	}
}

// A stub without the log writes nothing extra, so every rehearsal that greps the stub's output is unchanged.
func TestStubRequestLogOffWritesNothing(t *testing.T) {
	var l *stubRequestLog
	l.note(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
}
