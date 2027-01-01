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
	// CachedInputTokens is how many of InputTokens the engine read from its prefix cache, and nil when it did not say.
	// A miss the engine reported is 0, so nil is never read as one.
	CachedInputTokens *int64
	// ContentEvents is how many content events reached the client, set only when Accuracy is estimated.
	ContentEvents int64
	Accuracy      string
	// Incomplete is a response that did not reach its end.
	// For an event stream that is one without [DONE] and without a finish_reason on every choice it carried.
	// For any other body it is one that never started or does not parse.
	Incomplete bool
	// EngineError is set when the engine sent an error object, as the whole body or as an event of a stream.
	EngineError bool
	// EngineAborted is set when the engine ended a choice with finish_reason "abort", which vLLM sends for a request it
	// gave up, as when its server is told to stop.
	// The answer is not whole although the stream ends as a finished one does.
	// The usage object the engine sends after it still counts every token it generated, so Accuracy is not lowered.
	EngineAborted bool
}

// finishAbort is the finish_reason vLLM gives a request it aborted.
const finishAbort = "abort"

// engineUsage is the OpenAI usage object as vLLM and SGLang send it.
type engineUsage struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	// Details is decoded on its own, so a malformed one cannot cost the record its token counts.
	Details json.RawMessage `json:"prompt_tokens_details"`
}

// cached is the engine's count of prompt tokens read from its cache, and nil when it sent none that can be true.
// vLLM sends it only when started with --enable-prompt-tokens-details, so its absence says nothing about the cache.
func (u *engineUsage) cached() *int64 {
	var d struct {
		CachedTokens *int64 `json:"cached_tokens"`
	}
	if len(u.Details) == 0 || json.Unmarshal(u.Details, &d) != nil || d.CachedTokens == nil {
		return nil
	}
	if *d.CachedTokens < 0 || *d.CachedTokens > *u.PromptTokens {
		return nil
	}
	return d.CachedTokens
}

// valid reports whether the object carries both counts, each between 0 and MaxTokens.
// A usage object missing either count is treated as absent, because a half-known pair would record one side as zero.
// A count past MaxTokens is a broken object, and trusting it would swamp every total it is summed into.
func (u *engineUsage) valid() bool {
	return u != nil && u.PromptTokens != nil && u.CompletionTokens != nil &&
		*u.PromptTokens >= 0 && *u.CompletionTokens >= 0 && *u.PromptTokens <= MaxTokens && *u.CompletionTokens <= MaxTokens
}

// streamChunk is the envelope of a chat-completion stream chunk.
// Each member is decoded on its own, so a malformed one cannot hide the others.
type streamChunk struct {
	Choices json.RawMessage `json:"choices"`
	Usage   json.RawMessage `json:"usage"`
	Error   json.RawMessage `json:"error"`
}

// streamChoice is the part of one choice the meter reads.
type streamChoice struct {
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
	// Index is absent for the single choice some engines send without one, which is choice 0.
	// It is decoded on its own, so a malformed index loses only the finish marker, not the content.
	Index json.RawMessage `json:"index"`
}

// choiceIndex reads the index of a choice that finished, and ok false when it does not name one of the requested choices.
func (m *Meter) choiceIndex(raw json.RawMessage) (int, bool) {
	n := m.requested()
	t := bytes.TrimSpace(raw)
	// An absent index names choice 0 only when one choice was requested; with more it identifies nothing.
	if len(t) == 0 {
		return 0, n == 1
	}
	var i int
	// json.Unmarshal leaves an int untouched for null, so null is refused before it can read as choice 0.
	if bytes.Equal(t, []byte("null")) || json.Unmarshal(t, &i) != nil || i < 0 || i >= n {
		return 0, false
	}
	return i, true
}

// isError reports whether an error member is an error object, as OpenAI-compatible engines send one.
// Absent, null, false or any other non-object value is not an error.
func isError(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && t[0] == '{'
}

// parseUsage returns the usage object when it is one the meter can trust, and nil otherwise.
func parseUsage(raw json.RawMessage) *engineUsage {
	// Only an object can carry counts, so the null most content chunks send is skipped without a decode.
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' {
		return nil
	}
	var u engineUsage
	if json.Unmarshal(t, &u) != nil || !u.valid() {
		return nil
	}
	return &u
}

// maxChoices bounds the choices a stream may end by finish_reason alone.
// A request for more, or for an unknown number, ends only at [DONE], so the meter's set of finished choices stays small.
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
	// shape follows the nesting of a JSON body once it is too large to buffer.
	shape jsonShape

	line      []byte
	data      []byte
	hasData   bool
	lineLimit bool
	// skipEvent is set when part of the current event was too long to keep, so the rest of it is skipped up to the
	// blank line that ends it rather than read as an event of its own.
	skipEvent bool
	// pendingCR is set when the last line ended in a CR, whose LF may arrive in the next write.
	pendingCR bool

	usage *engineUsage
	// running is set when usage came on a chunk that carried a choice, and not on the usage chunk that ends a stream.
	running bool
	// atFinish is set when the last count came on the event that finished its choice, and nothing that may hold output followed.
	atFinish bool
	events   int64
	// ended is set by [DONE]: the engine said the response was over.
	ended bool
	// finished holds the requested choice indices, 0 to want-1, that have had their finish_reason.
	// An index outside that range never counts, so it cannot stand in for a requested one.
	finished map[int]bool
	// want is how many choices the request asked for: 1 until ExpectChoices says otherwise, and -1 when unknown.
	// A stream without [DONE] ends only when every requested choice has finished, and never when want is unknown or
	// past maxChoices.
	want int
	// wantSet is set once ExpectChoices has been called, so the zero Meter means one choice.
	wantSet bool
	// errored is set by an event that carried an error object.
	errored bool
	// aborted is set by a choice the engine ended with finishAbort.
	aborted bool
}

// ExpectChoices tells the meter how many choices the request asked for (n), so a stream that finished only some of
// them before it closed is not read as complete.
// A count the gateway could not read is 0 or less, and then only [DONE] ends the stream.
func (m *Meter) ExpectChoices(n int) {
	m.wantSet = true
	m.want = n
	if n <= 0 {
		m.want = -1
	}
}

// requested is how many choices a stream may end by finish_reason alone, 0 when only [DONE] may end it.
func (m *Meter) requested() int {
	switch {
	case !m.wantSet:
		return 1
	case m.want < 1 || m.want > maxChoices:
		return 0
	default:
		return m.want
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
			// Past the buffer bound only the nesting is followed, so a body cut inside its outer object is still seen as cut.
			m.shape.scan(b)
			return
		}
		if len(m.body)+len(b) > maxJSONBody {
			m.shape.scan(m.body)
			m.shape.scan(b)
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

// jsonShape follows a JSON text's nesting across writes without keeping it, so a body too large to buffer can still
// be told whole or cut.
// It does not validate the text; it only says whether every object, array and string that opened has closed.
type jsonShape struct {
	depth    int
	opened   bool
	inString bool
	escaped  bool
}

func (s *jsonShape) scan(b []byte) {
	for _, c := range b {
		switch {
		case s.inString:
			switch {
			case s.escaped:
				s.escaped = false
			case c == '\\':
				s.escaped = true
			case c == '"':
				s.inString = false
			}
		case c == '"':
			s.inString = true
		case c == '{' || c == '[':
			s.depth++
			s.opened = true
		case c == '}' || c == ']':
			s.depth--
		}
	}
}

// closed reports whether the outermost value opened and every nesting it began has ended.
func (s *jsonShape) closed() bool { return s.opened && s.depth == 0 && !s.inString }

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
		m.skipEvent, m.atFinish, m.data, m.hasData = true, false, nil, false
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
		m.skipEvent, m.atFinish, m.data, m.hasData = true, false, nil, false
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
	// The ordinary chunk decodes in one pass.
	// Only a chunk that fails it is decoded member by member, so a malformed member loses only itself.
	var fast struct {
		Choices []streamChoice  `json:"choices"`
		Usage   json.RawMessage `json:"usage"`
		Error   json.RawMessage `json:"error"`
	}
	var choices []streamChoice
	// ofChoice is set when the chunk names any choice, readable or not, so its count is that choice's and not the request's.
	ofChoice := false
	var usageRaw, errorRaw json.RawMessage
	if json.Unmarshal(data, &fast) == nil {
		choices, usageRaw, errorRaw = fast.Choices, fast.Usage, fast.Error
		ofChoice = len(choices) > 0
	} else {
		var c streamChunk
		if json.Unmarshal(data, &c) != nil {
			return
		}
		usageRaw, errorRaw = c.Usage, c.Error
		var raws []json.RawMessage
		// A member that is no array is not the empty one a closing chunk carries.
		ofChoice = json.Unmarshal(c.Choices, &raws) != nil && len(c.Choices) > 0 || len(raws) > 0
		for _, raw := range raws {
			var ch streamChoice
			if json.Unmarshal(raw, &ch) == nil {
				choices = append(choices, ch)
			}
		}
	}
	if isError(errorRaw) {
		m.errored = true
	}
	finishes := false
	if ofChoice {
		m.atFinish = false
	}
	for _, ch := range choices {
		toolArgs := false
		for _, tc := range ch.Delta.ToolCalls {
			toolArgs = toolArgs || nonEmpty(tc.Function.Arguments)
		}
		if nonEmpty(ch.Delta.Content) || nonEmpty(ch.Delta.ReasoningContent) || toolArgs {
			m.events++
		}
		if !nonEmpty(ch.FinishReason) {
			continue
		}
		finishes = true
		if *ch.FinishReason == finishAbort {
			m.aborted = true
		}
		if idx, ok := m.choiceIndex(ch.Index); ok {
			if m.finished == nil {
				m.finished = map[int]bool{}
			}
			m.finished[idx] = true
		}
	}
	if u := parseUsage(usageRaw); u != nil {
		// Replaced, never added.
		// vLLM's continuous_usage_stats puts a running total on every chunk, and a final usage chunk restates the
		// whole request, so adding them would bill the same tokens many times over.
		m.usage, m.running, m.atFinish = u, ofChoice, finishes
	}
}

// wholeCount reports whether the last count covers the whole request, given that the stream ended.
//
// A running count does so only for a single choice that did not fail.
// vLLM counts each choice by itself on the chunks of that choice, so with several of them the last chunk's count leaves the others out.
// It also ends a failed stream with an error event and [DONE], and what it generated after its last count is then unknown.
// Only the count on the event that finished the choice is the last one: an event can carry tokens that show no text, so nothing else tells that none followed.
func (m *Meter) wholeCount() bool {
	return !m.running || (m.requested() == 1 && !m.errored && m.atFinish)
}

// anyAborted reports whether the engine aborted any choice of a whole JSON body.
// Choices that do not decode carry no finish reason to read, so they are not an abort.
func anyAborted(raw json.RawMessage) bool {
	var choices []struct {
		FinishReason *string `json:"finish_reason"`
	}
	if json.Unmarshal(raw, &choices) != nil {
		return false
	}
	for _, c := range choices {
		if c.FinishReason != nil && *c.FinishReason == finishAbort {
			return true
		}
	}
	return false
}

func nonEmpty(s *string) bool { return s != nil && *s != "" }

// streamEnded reports whether the engine ended the stream: [DONE], or a finish_reason on every requested choice.
// One choice's finish_reason is not enough with n > 1, because another choice can still be generating.
func (m *Meter) streamEnded() bool {
	n := m.requested()
	return m.ended || (n > 0 && len(m.finished) == n)
}

// Reading reports what the bytes seen so far establish.
//
// The engine's usage object wins whenever one arrived: final when the stream ended properly or the body was whole,
// partial when a running total was the last thing a stream that did not end carried, or when it covers less than the request.
// A stream without one, which is every stream cut before its final chunk, reports the content events the client
// received and no tokens, because an engine can pack several tokens into one event and a count of events is not a
// count of tokens.
func (m *Meter) Reading() Reading {
	if m.sse {
		ended := m.streamEnded()
		r := Reading{Incomplete: !ended, EngineError: m.errored, EngineAborted: m.aborted, Accuracy: AccuracyUnknown}
		switch {
		case m.usage != nil:
			r.InputTokens, r.OutputTokens = *m.usage.PromptTokens, *m.usage.CompletionTokens
			r.CachedInputTokens = m.usage.cached()
			r.Accuracy = AccuracyEnginePartial
			if ended && m.wholeCount() {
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
		// Too large to parse: a body whose outer object did not close was cut.
		return Reading{Accuracy: AccuracyUnknown, Incomplete: !m.shape.closed()}
	}
	// A body that is not valid JSON was cut before its object closed.
	// The members are raw, so decoding fails only on JSON that is not whole, never on a field of the wrong type.
	var body struct {
		Usage   json.RawMessage `json:"usage"`
		Error   json.RawMessage `json:"error"`
		Choices json.RawMessage `json:"choices"`
	}
	if json.Unmarshal(m.body, &body) != nil {
		return Reading{Accuracy: AccuracyUnknown, Incomplete: true}
	}
	r := Reading{Accuracy: AccuracyUnknown, EngineError: isError(body.Error), EngineAborted: anyAborted(body.Choices)}
	// The engine's counts are kept beside an error, as the stream path keeps them, so the cost of a failed request
	// that consumed tokens is not lost.
	if u := parseUsage(body.Usage); u != nil {
		r.InputTokens, r.OutputTokens, r.Accuracy = *u.PromptTokens, *u.CompletionTokens, AccuracyEngineFinal
		r.CachedInputTokens = u.cached()
	}
	return r
}
