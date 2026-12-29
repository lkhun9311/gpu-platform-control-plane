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
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
)

// Mutation that turns this red: end the reading quietly at the limit.
func TestAScrapeLongerThanTheLimitIsNoReading(t *testing.T) {
	line := "gpuaas_picks_total 1\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat(line, 3))
	}))
	defer srv.Close()
	for lines, whole := range map[int]bool{2: false, 3: true} {
		body, err := httpScrape(srv.Client(), "", int64(lines*len(line)))(context.Background(), releasesteps.GatewayReplica{Pod: "gw", URL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(body)
		if (err == nil) != whole {
			t.Errorf("a limit of %d lines read %q with the error %v, want whole = %v", lines, got, err, whole)
		}
		_ = body.Close()
	}
}
