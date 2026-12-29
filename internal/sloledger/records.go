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

// Package sloledger turns request records into the streaming objectives' counts, bounds and budget state.
//
// The gateway's counters are incremented when a handler returns, so a request held by a killed gateway is in none of them.
// This package reads the records instead: the gateway's synced arrive lines and its done lines, and the rows of a client that lists what it sent.
// A request that only one record knows about stays in the total as unknown, and an unknown widens the answer instead of being guessed.
// The design is docs/superpowers/specs/2026-12-29-streaming-slo-ledger-design.md.
package sloledger

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// GatewayLine is one line of the gateway's request record, with only the fields the objectives read.
type GatewayLine struct {
	Ev        string `json:"ev"`
	RequestID string `json:"requestId"`
	Tenant    string `json:"tenant"`
	// Stream is on the arrive line; nil means a gateway that did not write it, and then nothing says whether the request is in the objectives.
	Stream *bool `json:"stream"`

	Status                int    `json:"status"`
	EnteredUnixNanos      int64  `json:"enteredUnixNanos"`
	ArrivedUnixNanos      int64  `json:"arrivedUnixNanos"`
	FirstContentUnixNanos int64  `json:"firstContentUnixNanos"`
	EndedUnixNanos        int64  `json:"endedUnixNanos"`
	StreamOutcome         string `json:"streamOutcome"`
	Model                 string `json:"model"`
	MaxContentGapNanos    int64  `json:"maxContentGapNanos"`
	LastContentUnixNanos  int64  `json:"lastContentUnixNanos"`
	StreamEndedUnixNanos  int64  `json:"streamEndedUnixNanos"`
	FirstContentWaitNanos int64  `json:"firstContentWaitNanos"`
	FirstContentAtEnd     bool   `json:"firstContentAtEnd"`
}

// GatewayRecords is what one or more record files hold, with identical lines kept once.
type GatewayRecords struct {
	Arrives, Dones []GatewayLine
	// Truncated says that a file ended inside a line, so lines after it may be missing too.
	Truncated bool
	// Duplicates counts lines that were byte for byte a line already read.
	Duplicates int
	seen       map[string]struct{}
}

// ClientRow is one row of experiments/gateway-ha/loadgen, the client that lists every request it scheduled.
// None of its times is read, so the client's clock cannot enter a verdict.
type ClientRow struct {
	Step      int    `json:"step"`
	Seq       int    `json:"seq"`
	Status    int    `json:"status"`
	Outcome   string `json:"outcome"`
	Done      bool   `json:"done"`
	Attempts  int    `json:"attempts"`
	RequestID string `json:"request_id"`
}

// ClientMeta is the file the client writes beside its rows.
type ClientMeta struct {
	// RowsWritten is a pointer so a meta file without it is refused instead of read as zero rows.
	RowsWritten *int `json:"rows_written"`
}

// ClientRecords is what one client's row file holds.
type ClientRecords struct {
	Rows       []ClientRow
	Truncated  bool
	Duplicates int
	// Written is the number of rows the client says it wrote, or -1 when no meta file was given.
	Written int
}

// The client's outcomes, a closed vocabulary; a row with any other word is refused.
const (
	clientCompleted = "completed"
	clientStreamCut = "stream_cut"
	clientLimited   = "http_429"
	client5xx       = "http_5xx"
	clientHTTPOther = "http_other"
	clientTimeout   = "timeout"
	clientTransport = "transport"
	clientCancelled = "cancelled"
	clientUnsent    = "unsent"
)

var clientOutcomes = map[string]bool{
	clientCompleted: true, clientStreamCut: true, clientLimited: true, client5xx: true, clientHTTPOther: true,
	clientTimeout: true, clientTransport: true, clientCancelled: true, clientUnsent: true,
}

// statusFits reports whether the client writes the outcome under the status.
// A row whose two fields contradict each other is refused, because either could be the damaged one.
func statusFits(outcome string, status int) bool {
	switch outcome {
	case clientCompleted, clientStreamCut:
		return status == 200
	case clientLimited:
		return status == 429
	case client5xx:
		return status >= 500
	case clientHTTPOther:
		return status != 0 && status != 200 && status != 429 && status < 500
	case clientTransport, clientUnsent:
		return status == 0
	}
	// A timeout or a cancellation comes before the headers or after a 200.
	return status == 0 || status == 200
}

// readLines returns the whole lines of r.
//
// A last line without its newline is dropped and reported, because a process killed in a write leaves exactly that.
// A compressed file that ends early is the same case one layer down.
func readLines(r io.Reader) (lines [][]byte, truncated bool, err error) {
	b, err := io.ReadAll(r)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, false, err
	}
	truncated = err != nil
	parts := bytes.Split(b, []byte("\n"))
	if last := parts[len(parts)-1]; len(bytes.TrimSpace(last)) > 0 {
		truncated = true
	}
	for _, p := range parts[:len(parts)-1] {
		if len(bytes.TrimSpace(p)) > 0 {
			lines = append(lines, p)
		}
	}
	return lines, truncated, nil
}

// Add reads one record file into g.
//
// A whole line that is not a record is an error and not an unknown request: one damaged line says nothing about how many are damaged.
func (g *GatewayRecords) Add(name string, r io.Reader) error {
	lines, truncated, err := readLines(r)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	g.Truncated = g.Truncated || truncated
	if g.seen == nil {
		g.seen = map[string]struct{}{}
	}
	for i, raw := range lines {
		if _, dup := g.seen[string(raw)]; dup {
			g.Duplicates++
			continue
		}
		g.seen[string(raw)] = struct{}{}
		var l GatewayLine
		if err := json.Unmarshal(raw, &l); err != nil {
			return fmt.Errorf("%s: line %d is not a record: %w", name, i+1, err)
		}
		switch {
		case l.RequestID == "":
			return fmt.Errorf("%s: line %d has no requestId", name, i+1)
		case l.Ev == "arrive":
			g.Arrives = append(g.Arrives, l)
		case l.Ev == "done":
			g.Dones = append(g.Dones, l)
		default:
			return fmt.Errorf("%s: line %d has the event %q, which is neither arrive nor done", name, i+1, l.Ev)
		}
	}
	return nil
}

// ReadClient reads a client's rows, and its meta file when there is one.
func ReadClient(name string, rows, meta io.Reader) (*ClientRecords, error) {
	c := &ClientRecords{Written: -1}
	if meta != nil {
		var m ClientMeta
		if err := json.NewDecoder(meta).Decode(&m); err != nil {
			return nil, fmt.Errorf("%s: the meta file is not JSON: %w", name, err)
		}
		if m.RowsWritten == nil || *m.RowsWritten < 0 {
			return nil, fmt.Errorf("%s: the meta file does not say how many rows were written", name)
		}
		c.Written = *m.RowsWritten
	}
	lines, truncated, err := readLines(rows)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	c.Truncated = truncated
	seen := map[string]struct{}{}
	for i, raw := range lines {
		if _, dup := seen[string(raw)]; dup {
			c.Duplicates++
			continue
		}
		seen[string(raw)] = struct{}{}
		var row ClientRow
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, fmt.Errorf("%s: line %d is not a row: %w", name, i+1, err)
		}
		if !clientOutcomes[row.Outcome] {
			return nil, fmt.Errorf("%s: line %d has the outcome %q, which the client does not write", name, i+1, row.Outcome)
		}
		if !statusFits(row.Outcome, row.Status) {
			return nil, fmt.Errorf("%s: line %d has the outcome %q under the status %d, which the client does not write", name, i+1, row.Outcome, row.Status)
		}
		c.Rows = append(c.Rows, row)
	}
	return c, nil
}

// Open opens a record file, through gzip when its name ends in .gz.
func Open(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(path, ".gz") {
		return f, nil
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return struct {
		io.Reader
		io.Closer
	}{z, f}, nil
}
