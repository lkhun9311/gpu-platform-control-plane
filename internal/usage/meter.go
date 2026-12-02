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

// Package usage keeps the per-tenant usage ledger: the tokens each request was served, and what they cost.
//
// Unlike the operations ledger in internal/ledger, which is a projection that can be rebuilt from the cluster, these
// records are the only account of what was served, so they live in their own file with their own schema.
package usage

import (
	"bytes"
	"encoding/json"
)

// Where the token counts of a record came from.
const (
	// SourceEngine is the engine's own usage object: prompt and completion tokens as the engine counted them.
	SourceEngine = "engine"
	// SourceCounted is a stream that ended without a usage object, so output tokens are the content events that reached
	// the client and input tokens are unknown, recorded as zero.
	SourceCounted = "counted"
	// SourceNone is a response that carried no usage the meter could read, so both counts are zero.
	SourceNone = "none"
)

// maxJSONBody bounds the non-streaming body the meter keeps until the response ends.
// A body past it is not parsed, and the record says its usage was unknown rather than guessing.
const maxJSONBody = 8 << 20

// maxEventBytes bounds one server-sent event, so an upstream that never ends a line cannot grow the meter without limit.
const maxEventBytes = 1 << 20

// Reading is what the meter could establish about one response.
type Reading struct {
	InputTokens  int64
	OutputTokens int64
	Source       string
}

// engineUsage is the OpenAI usage object as vLLM and SGLang send it.
type engineUsage struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
}

// valid reports whether the object carries both counts, non-negative.
// A usage object missing either count is treated as absent, because a half-known pair would bill one side as zero.
func (u *engineUsage) valid() bool {
	return u != nil && u.PromptTokens != nil && u.CompletionTokens != nil && *u.PromptTokens >= 0 && *u.CompletionTokens >= 0
}

// streamChunk is the part of a chat-completion stream chunk the meter reads.
type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
			// ToolCalls carries generated function arguments, which are output tokens like content.
			ToolCalls []struct {
				Function struct {
					Arguments *string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *engineUsage `json:"usage"`
}

// Meter reads the response bytes that reached the client and finds the tokens they carried.
//
// It sees only what the gateway wrote toward the client, never an abandoned attempt, so a request the gateway retried
// on another backend is metered on the one answer the client got.
// It is not safe for concurrent use; the proxy writes one response from one goroutine.
type Meter struct {
	decided bool
	sse     bool

	body     []byte
	overflow bool

	line      []byte
	data      []byte
	hasData   bool
	lineLimit bool
	// pendingCR is set when the last line ended in a CR, whose LF may arrive in the next write.
	pendingCR bool

	usage  *engineUsage
	events int64
}

// Write feeds the meter the next bytes that reached the client.
func (m *Meter) Write(b []byte) {
	if !m.decided {
		i := firstNonSpace(b)
		if i < 0 {
			return
		}
		m.decided = true
		// A JSON body begins with an object; anything else from a chat-completion endpoint is an event stream.
		// The request's stream flag is not trusted for this, because an engine can answer either way.
		m.sse = b[i] != '{'
	}
	if !m.sse {
		if m.overflow {
			return
		}
		if len(m.body)+len(b) > maxJSONBody {
			m.overflow, m.body = true, nil
			return
		}
		m.body = append(m.body, b...)
		return
	}
	// An event stream's lines end in CRLF, LF or a bare CR, so a CR ends a line at once and an LF straight after it,
	// even in the next write, is the rest of the same line end.
	for len(b) > 0 {
		if m.pendingCR {
			m.pendingCR = false
			if b[0] == '\n' {
				b = b[1:]
				continue
			}
		}
		j := bytes.IndexAny(b, "\r\n")
		if j < 0 {
			m.appendLine(b)
			return
		}
		m.appendLine(b[:j])
		m.endLine()
		m.pendingCR = b[j] == '\r'
		b = b[j+1:]
	}
}

func firstNonSpace(b []byte) int {
	for i, c := range b {
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return i
		}
	}
	return -1
}

func (m *Meter) appendLine(b []byte) {
	if m.lineLimit {
		return
	}
	if len(m.line)+len(b) > maxEventBytes {
		m.lineLimit, m.line = true, nil
		return
	}
	m.line = append(m.line, b...)
}

// endLine handles one complete line of the event stream.
func (m *Meter) endLine() {
	line := m.line
	over := m.lineLimit
	m.line, m.lineLimit = m.line[:0], false
	if over {
		// The line was too long to keep, so the event it belongs to is dropped whole rather than read in part.
		m.data, m.hasData = nil, false
		return
	}
	if len(line) == 0 {
		m.dispatch()
		return
	}
	rest, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		// Comments and the other event fields carry no tokens.
		return
	}
	rest = bytes.TrimPrefix(rest, []byte{' '})
	if m.hasData {
		m.data = append(m.data, '\n')
	}
	if len(m.data)+len(rest) > maxEventBytes {
		m.data, m.hasData = nil, false
		return
	}
	m.data = append(m.data, rest...)
	m.hasData = true
}

// dispatch reads one complete event.
//
// Only a complete event counts: the client cannot parse half an event either, so a stream cut inside one has not
// delivered its token.
func (m *Meter) dispatch() {
	if !m.hasData {
		return
	}
	data := m.data
	m.data, m.hasData = m.data[:0], false
	if bytes.Equal(data, []byte("[DONE]")) {
		return
	}
	var c streamChunk
	if json.Unmarshal(data, &c) != nil {
		return
	}
	for _, ch := range c.Choices {
		toolArgs := false
		for _, tc := range ch.Delta.ToolCalls {
			toolArgs = toolArgs || nonEmpty(tc.Function.Arguments)
		}
		if nonEmpty(ch.Delta.Content) || nonEmpty(ch.Delta.ReasoningContent) || toolArgs {
			m.events++
		}
	}
	if c.Usage.valid() {
		// Replaced, never added.
		// vLLM's continuous_usage_stats puts a running total on every chunk, and a final usage chunk restates the
		// whole request, so adding them would bill the same tokens many times over.
		u := *c.Usage
		m.usage = &u
	}
}

func nonEmpty(s *string) bool { return s != nil && *s != "" }

// Reading reports what the bytes seen so far establish.
//
// The engine's usage object wins whenever one arrived.
// A stream without one, which is every stream cut before its final chunk, falls back to counting the content events
// the client received, one token per event, and leaves the input unknown.
// That count is a lower bound when the engine packs several tokens into one event, which is why the record names
// its source rather than passing it off as the engine's.
func (m *Meter) Reading() Reading {
	if m.usage != nil {
		return Reading{InputTokens: *m.usage.PromptTokens, OutputTokens: *m.usage.CompletionTokens, Source: SourceEngine}
	}
	if m.sse {
		if m.events > 0 {
			return Reading{OutputTokens: m.events, Source: SourceCounted}
		}
		return Reading{Source: SourceNone}
	}
	if !m.decided || m.overflow {
		return Reading{Source: SourceNone}
	}
	var body struct {
		Usage *engineUsage `json:"usage"`
	}
	if json.Unmarshal(m.body, &body) != nil || !body.Usage.valid() {
		return Reading{Source: SourceNone}
	}
	return Reading{InputTokens: *body.Usage.PromptTokens, OutputTokens: *body.Usage.CompletionTokens, Source: SourceEngine}
}
