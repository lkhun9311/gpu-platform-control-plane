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
	"net/http"
	"sync"
	"time"
)

// stubRequestLogKey marks the stub's per-request lines, so a scorer can pick them out of a log that also carries
// the stub's start-up lines.
const stubRequestLogKey = "stubRequest"

// stubDestinationHeader is the Gateway API Inference Extension's destination header.
// The endpoint picker writes it and the proxy in front of the engines routes by it, so the value an engine receives
// is the picker's decision as the proxy forwarded it.
const stubDestinationHeader = "X-Gateway-Destination-Endpoint"

// stubRequestLog writes one JSON line per chat request the stub receives: the request's ID, the destination the
// picker named, and the address the stub itself serves on.
//
// The inference-extension experiment (docs/superpowers/specs/2026-12-05-gie-epp-arms-design.md) checks that every
// request reached the endpoint the picker chose, and only the engine can say which engine a request reached.
// A line is written on arrival, before any wait, so a request the client cancels is still counted where it landed.
type stubRequestLog struct {
	mu   sync.Mutex
	out  io.Writer
	self string
}

// stubRequestLine is one line of the log.
type stubRequestLine struct {
	RequestID string `json:"requestId"`
	// Destination is every value of the destination header, in order, so a request carrying two is visible as such.
	Destination []string `json:"destination"`
	Self        string   `json:"self"`
	UnixNanos   int64    `json:"unixNanos"`
}

// note writes r's line; a nil log writes nothing, so every other stub caller is unchanged.
func (l *stubRequestLog) note(r *http.Request) {
	if l == nil {
		return
	}
	line, err := json.Marshal(map[string]stubRequestLine{stubRequestLogKey: {
		RequestID:   r.Header.Get("X-Request-Id"),
		Destination: append([]string{}, r.Header.Values(stubDestinationHeader)...),
		Self:        l.self,
		UnixNanos:   time.Now().UnixNano(),
	}})
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.out.Write(append(line, '\n'))
}
