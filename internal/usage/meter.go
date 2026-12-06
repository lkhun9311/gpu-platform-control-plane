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
// It is best-effort usage telemetry, not a billing record.
// A record can be lost to a full queue, a failed disk or a killed process, and every such loss is counted rather
// than recovered.
//
// Unlike the operations ledger in internal/ledger, which is a projection that can be rebuilt from the cluster, these
// records are the only account of what was served, so they live in their own file with their own schema.
package usage

import (
	"bytes"
	"encoding/json"
)

// maxJSONBody bounds the non-streaming body the meter keeps until the response ends.
// A body past it is not parsed, and the record says its usage was unknown rather than guessing.
const maxJSONBody = 8 << 20

// maxEventBytes bounds one server-sent event, so an upstream that never ends a line cannot grow the meter without limit.
const maxEventBytes = 1 << 20

// Reading is what the meter could establish about one response.
type Reading struct {
	// InputTokens and OutputTokens are the engine's counts, set only when Accuracy is an engine one.
	InputTokens  int64
	OutputTokens int64
	// ContentEvents is how many content events reached the client, set only when Accuracy is estimated.
	ContentEvents int64
	Accuracy      string
	// Incomplete is a response that did not reach its end.
	// For an event stream that is one without [DONE] and without a finish_reason on every choice it carried.
	// For any other body it is one that never started or does not parse.
	Incomplete bool
	// EngineError is set when the engine sent an error object, as the whole body or as an event of a stream.
	EngineError bool
}

// engineUsage is the OpenAI usage object as vLLM and SGLang send it.
type engineUsage struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
}

// valid reports whether the object carries both counts, each between 0 and MaxTokens.
// A usage object missing either count is treated as absent, because a half-known pair would record one side as zero.
// A count past MaxTokens is a broken object, and trusting it would swamp every total it is summed into.
func (u *engineUsage) valid() bool {
	return u != nil && u.PromptTokens != nil && u.CompletionTokens != nil &&
		*u.PromptTokens >= 0 && *u.CompletionTokens >= 0 && *u.PromptTokens <= MaxTokens && *u.CompletionTokens <= MaxTokens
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
		FinishReason *string `json:"finish_reason"`
		Index        int     `json:"index"`
	} `json:"choices"`
	// Usage and Error are decoded on their own, so a usage count of the wrong type cannot hide the rest of the chunk.
	Usage json.RawMessage `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// isError reports whether an error member is an error object, as OpenAI-compatible engines send one.
// Absent, null, false or any other non-object value is not an error.
func isError(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && t[0] == '{'
}

// parseUsage returns the usage object when it is one the meter can trust, and nil otherwise.
func parseUsage(raw json.RawMessage) *engineUsage {
	var u engineUsage
	if len(raw) == 0 || json.Unmarshal(raw, &u) != nil || !u.valid() {
		return nil
	}
	return &u
}

// maxChoices bounds the choice indices one stream's meter tracks.
// Past it the stream ends only at [DONE], so a backend inventing indices cannot grow the meter without limit.
const maxChoices = 128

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
	// skipEvent is set when part of the current event was too long to keep, so the rest of it is skipped up to the
	// blank line that ends it rather than read as an event of its own.
	skipEvent bool
	// pendingCR is set when the last line ended in a CR, whose LF may arrive in the next write.
	pendingCR bool

	usage  *engineUsage
	events int64
	// ended is set by [DONE]: the engine said the response was over.
	ended bool
	// choices records each choice index seen, and whether that choice has had its finish_reason.
	// The stream also ends when every choice it carried has finished.
	choices map[int]bool
	// tooManyChoices is set when a stream carried more than maxChoices indices; then only [DONE] ends it.
	tooManyChoices bool
	// want is how many choices the request asked for, 0 when unknown.
	// A stream without [DONE] ends only when that many choices have each had a finish_reason.
	want int
	// errored is set by an event that carried an error object.
	errored bool
}

// ExpectChoices tells the meter how many choices the request asked for (n), so a stream that finished only some of
// them before it closed is not read as complete.
func (m *Meter) ExpectChoices(n int) {
	if n > 0 {
		m.want = n
	}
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
	if len(line) == 0 && !over {
		if m.skipEvent {
			m.skipEvent, m.data, m.hasData = false, m.data[:0], false
			return
		}
		m.dispatch()
		return
	}
	if over {
		// The line was too long to keep, so the event it belongs to is dropped whole rather than read in part.
		m.skipEvent, m.data, m.hasData = true, nil, false
		return
	}
	if m.skipEvent {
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
		m.skipEvent, m.data, m.hasData = true, nil, false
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
		m.ended = true
		return
	}
	var c streamChunk
	if json.Unmarshal(data, &c) != nil {
		return
	}
	if isError(c.Error) {
		m.errored = true
	}
	if m.choices == nil && len(c.Choices) > 0 {
		m.choices = map[int]bool{}
	}
	for _, ch := range c.Choices {
		toolArgs := false
		for _, tc := range ch.Delta.ToolCalls {
			toolArgs = toolArgs || nonEmpty(tc.Function.Arguments)
		}
		if nonEmpty(ch.Delta.Content) || nonEmpty(ch.Delta.ReasoningContent) || toolArgs {
			m.events++
		}
		if _, seen := m.choices[ch.Index]; !seen && len(m.choices) >= maxChoices {
			m.tooManyChoices = true
			continue
		}
		m.choices[ch.Index] = m.choices[ch.Index] || nonEmpty(ch.FinishReason)
	}
	if u := parseUsage(c.Usage); u != nil {
		// Replaced, never added.
		// vLLM's continuous_usage_stats puts a running total on every chunk, and a final usage chunk restates the
		// whole request, so adding them would bill the same tokens many times over.
		m.usage = u
	}
}

func nonEmpty(s *string) bool { return s != nil && *s != "" }

// streamEnded reports whether the engine ended the stream: [DONE], or a finish_reason on every choice it carried.
// One choice's finish_reason is not enough with n > 1, because another choice can still be generating.
func (m *Meter) streamEnded() bool {
	if m.ended {
		return true
	}
	if len(m.choices) == 0 || m.tooManyChoices || len(m.choices) < m.want {
		return false
	}
	for _, finished := range m.choices {
		if !finished {
			return false
		}
	}
	return true
}

// Reading reports what the bytes seen so far establish.
//
// The engine's usage object wins whenever one arrived: final when the stream ended properly or the body was whole,
// partial when a running total was the last thing a stream that did not end carried.
// A stream without one, which is every stream cut before its final chunk, reports the content events the client
// received and no tokens, because an engine can pack several tokens into one event and a count of events is not a
// count of tokens.
func (m *Meter) Reading() Reading {
	if m.sse {
		ended := m.streamEnded()
		r := Reading{Incomplete: !ended, EngineError: m.errored, Accuracy: AccuracyUnknown}
		switch {
		case m.usage != nil:
			r.InputTokens, r.OutputTokens = *m.usage.PromptTokens, *m.usage.CompletionTokens
			r.Accuracy = AccuracyEnginePartial
			if ended {
				r.Accuracy = AccuracyEngineFinal
			}
		case m.events > 0:
			r.ContentEvents, r.Accuracy = m.events, AccuracyEstimated
		}
		return r
	}
	// A body that never started did not reach its end.
	if !m.decided {
		return Reading{Accuracy: AccuracyUnknown, Incomplete: true}
	}
	if m.overflow {
		return Reading{Accuracy: AccuracyUnknown}
	}
	// A body that is not valid JSON was cut before its object closed.
	// A whole body whose usage has the wrong type is still whole, so validity is judged apart from the fields.
	if !json.Valid(m.body) {
		return Reading{Accuracy: AccuracyUnknown, Incomplete: true}
	}
	var body struct {
		Usage json.RawMessage `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	_ = json.Unmarshal(m.body, &body)
	r := Reading{Accuracy: AccuracyUnknown, EngineError: isError(body.Error)}
	// The engine's counts are kept beside an error, as the stream path keeps them, so the cost of a failed request
	// that consumed tokens is not lost.
	if u := parseUsage(body.Usage); u != nil {
		r.InputTokens, r.OutputTokens, r.Accuracy = *u.PromptTokens, *u.CompletionTokens, AccuracyEngineFinal
	}
	return r
}
