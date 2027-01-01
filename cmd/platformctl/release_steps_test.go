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
	"reflect"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
)

// A plan that was mistyped is refused whole, because a step read as something else would be a weight nobody asked for.
func TestParseSteps(t *testing.T) {
	got, err := parseSteps("10:1m,50:90s,100:5m")
	want := []releasesteps.Step{{Weight: 10, Observe: time.Minute}, {Weight: 50, Observe: 90 * time.Second}, {Weight: 100, Observe: 5 * time.Minute}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("parseSteps = %v, %v", got, err)
	}
	for _, bad := range []string{"", "10", "10:", ":1m", "ten:1m", "10:1m,", "10:1m;50:1m", "10:60"} {
		if got, err := parseSteps(bad); err == nil {
			t.Errorf("parseSteps(%q) = %v, want an error", bad, got)
		}
	}
}

func TestParseSelector(t *testing.T) {
	got, err := parseSelector("app.kubernetes.io/component=gateway,tier=edge")
	if err != nil || !reflect.DeepEqual(got, map[string]string{"app.kubernetes.io/component": "gateway", "tier": "edge"}) {
		t.Fatalf("parseSelector = %v, %v", got, err)
	}
	// An empty selector would read every Pod of the namespace as a gateway.
	for _, bad := range []string{"", "gateway", "=gateway", "tier=", "a=b,"} {
		if got, err := parseSelector(bad); err == nil {
			t.Errorf("parseSelector(%q) = %v, want an error", bad, got)
		}
	}
}

// The gateway is named in full or the command does nothing: a default address could be another cluster's gateway.
func TestTheDriverNeedsItsGatewayNamed(t *testing.T) {
	for _, g := range []gatewayFlags{{}, {url: "http://gw", keys: "/keys"}, {url: "http://gw", namespace: "sys"}, {keys: "/keys", namespace: "sys"}} {
		g.selector = "a=b"
		if _, err := g.driver(nil); err == nil {
			t.Errorf("a driver was built from %+v", g)
		}
	}
}
