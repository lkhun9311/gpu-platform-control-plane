package gateway

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// contentScanner finds the server-sent events in a stream that carry generated content, one byte at a time.
//
// An event carries content when it holds a "content" or "text" key whose value is a non-empty JSON string.
// That covers choices[].delta.content on a chat stream and choices[].text on a completions stream.
// It excludes the role-only first chunk (content ""), a null content, a tool-call-only delta, a usage-only chunk and [DONE].
// A "reasoning_content" key is a different key and does not count, so reasoning tokens are not content here.
//
// Only the value of a data field is lexed, because a comment line or another field is never part of the payload an SSE client builds.
// It is a lexer, not a parser: it tracks JSON string boundaries and escapes, so a key name quoted inside a content value is not read as a key.
// All of its state is fixed-size, so a chunk split anywhere, even inside a key or an escape, is scanned with no buffering and no allocation.
// A raw line ending cannot occur inside a valid JSON string, so string state is reset at every line end and a malformed line cannot poison the next one.
// Between tokens it is JSON whitespace, though, and an SSE client joins an event's data lines with one, so a key on one data line and its value on the next are still read as a pair.
type contentScanner struct {
	inString, escaped bool
	// key holds the first bytes of the string being lexed, enough to compare against the two key names.
	key    [len("content") + 1]byte
	keyLen int
	// expect is where a candidate key has got to: a colon after the key, then a quote opening the value, then the value's first byte.
	expect scanStep
	// hasContent is set once the current event has shown a non-empty content value.
	hasContent bool
	// errored is set once an event whose payload has a top-level "error" object has ended, and it stays set for the stream.
	// Deeper ones are data the answer carries, such as a tool result, and not the engine's failure.
	// Engines report a failure under the 200 they already sent this way, and end the stream properly after it.
	// An error after [DONE] does not set it, because the answer had already ended.
	errored bool
	// errorKey is the same for the event still being read, half of which is nothing a client can parse.
	errorKey bool
	// depth is how many JSON objects and arrays the current event has open.
	depth int
	// ended is set once a [DONE] event has ended, doneLine once one of the current event's lines was [DONE], and donePos is how far the current line has matched it, -1 when it cannot.
	// moreData is set at an event's second data line, whose text a client joins to the first, so the payload is not [DONE].
	ended, doneLine, hasData, moreData bool
	donePos                            int8
	// atLineStart and pendingCR carry line-ending state across chunks.
	// An event ends at a blank line, and SSE lines end in CRLF, LF or CR, so a CRLF must count as one ending.
	atLineStart, pendingCR bool
	// bom is how much of a leading byte order mark has been read, which a client discards, and -1 once the stream is past it.
	bom int8
	// field is how far the current line has matched "data:", fieldData once it has, and fieldSkip when it cannot.
	// Its zero value is a line's start, so the first line of a stream is read like every other.
	field int8
}

// dataPrefix is the field name, with its colon, whose value an SSE client hands on as the event's payload.
const dataPrefix = "data:"

const (
	fieldData = int8(len(dataPrefix))
	fieldSkip = int8(-1)
)

type scanStep uint8

const (
	stepNone scanStep = iota
	stepColon
	stepQuote
	stepFirstByte
	// stepErrorColon and stepErrorObject follow an "error" key, which counts only when its value opens an object, because engines also send "error": null.
	stepErrorColon
	stepErrorObject
)

// scan reads b and returns how many content-bearing events it completed.
func (s *contentScanner) scan(b []byte) int {
	done := 0
	for _, ch := range b {
		if s.bom >= 0 {
			if ch == utf8BOM[s.bom] {
				s.bom++
				if int(s.bom) == len(utf8BOM) {
					s.bom = -1
				}
				continue
			}
			if s.bom > 0 {
				// Part of a mark is content after all, so the line it begins is no field this reads.
				s.field, s.atLineStart = fieldSkip, false
			}
			s.bom = -1
		}
		if s.pendingCR {
			s.pendingCR = false
			if ch == '\n' {
				continue
			}
		}
		if ch == '\r' || ch == '\n' {
			if s.atLineStart {
				if s.hasContent {
					done++
				}
				s.errored = s.errored || s.errorKey && !s.ended
				s.ended = s.ended || s.doneLine && !s.moreData
				s.hasContent, s.errorKey, s.doneLine, s.hasData, s.moreData = false, false, false, false, false
				s.depth = 0
				s.expect = stepNone
			}
			if s.field == int8(len("data")) {
				// A line that is only the field's name is an empty data line.
				s.moreData, s.hasData = s.moreData || s.hasData, true
			}
			s.doneLine = s.doneLine || int(s.donePos) == len(donePayload)
			if s.inString {
				s.inString, s.escaped, s.expect = false, false, stepNone
			}
			s.atLineStart, s.pendingCR, s.field, s.donePos = true, ch == '\r', 0, 0
			continue
		}
		s.atLineStart = false
		switch {
		case s.field == fieldData:
			s.matchDone(ch)
			s.lex(ch)
		case s.field == fieldSkip:
			// The rest of a comment or another field's line is not payload.
		case ch == dataPrefix[s.field]:
			s.field++
			if s.field == fieldData {
				s.moreData, s.hasData = s.moreData || s.hasData, true
			}
		default:
			s.field = fieldSkip
		}
	}
	return done
}

// donePayload is the data that ends an OpenAI-style stream.
const donePayload = "[DONE]"

// matchDone follows the current data line against donePayload, whose leading space is the field's own.
func (s *contentScanner) matchDone(ch byte) {
	switch {
	case s.donePos == 0 && ch == ' ':
	case s.donePos >= 0 && int(s.donePos) < len(donePayload) && ch == donePayload[s.donePos]:
		s.donePos++
	default:
		s.donePos = -1
	}
}

// lex advances the JSON lexer by one byte that is not a line ending.
func (s *contentScanner) lex(ch byte) {
	if s.inString {
		if s.expect == stepFirstByte {
			// The byte after the value's opening quote decides it: a closing quote is the empty string, anything else, an escape included, is content.
			s.expect = stepNone
			if ch != '"' {
				s.hasContent = true
			}
		}
		switch {
		case s.escaped:
			s.escaped = false
			s.keyLen = len(s.key)
		case ch == '\\':
			s.escaped = true
		case ch == '"':
			s.inString = false
			switch {
			case s.isContentKey():
				s.expect = stepColon
			case s.depth == 1 && s.keyLen == len("error") && string(s.key[:s.keyLen]) == "error":
				s.expect = stepErrorColon
			}
		default:
			if s.keyLen < len(s.key) {
				s.key[s.keyLen] = ch
				s.keyLen++
			} else {
				// Marked as too long, so a longer string that merely starts with a key name is not taken for it.
				s.keyLen = len(s.key)
			}
		}
		return
	}
	switch ch {
	case ' ', '\t':
		return
	case '{', '[':
		s.depth++
	case '}', ']':
		s.depth--
	}
	switch {
	case s.expect == stepColon && ch == ':':
		s.expect = stepQuote
	case s.expect == stepQuote && ch == '"':
		s.inString, s.keyLen, s.expect = true, 0, stepFirstByte
	case s.expect == stepErrorColon && ch == ':':
		s.expect = stepErrorObject
	case s.expect == stepErrorObject && ch == '{':
		s.errorKey, s.expect = true, stepNone
	case ch == '"':
		s.inString, s.keyLen, s.expect = true, 0, stepNone
	default:
		s.expect = stepNone
	}
}

// isContentKey reports whether the string just closed was exactly "content" or "text".
func (s *contentScanner) isContentKey() bool {
	if s.keyLen >= len(s.key) {
		return false
	}
	// A switch on a converted byte slice compares in place, so this does not allocate.
	switch string(s.key[:s.keyLen]) {
	case "content", "text":
		return true
	}
	return false
}

// streamTiming observes time to first content and the gaps between content events for one streamed response.
//
// It is the gateway's one first-content detector: the histograms and the request record's firstContentUnixNanos both read it, so the two cannot disagree on what content is or when it left.
// It is fed by statusRecorder and observes only at a flush that returned without error.
// A Write only fills net/http's buffer, so stamping there would report content the client had not been sent.
// The observers are resolved once when the stream starts, so a chunk costs a scan and, at most, two histogram observations.
type streamTiming struct {
	entry       time.Time
	first, gaps prometheus.Observer
	scanner     contentScanner
	// active is set when the committed response is a 2xx event stream; anything else is never scanned.
	active bool
	// opaque is set when the committed response is a 2xx the scanner cannot read, so finding no content in it means nothing.
	opaque bool
	// pending counts content events written but not yet flushed.
	pending int
	// last is when the previous content event was flushed, zero before the first.
	last time.Time
	// firstAt is when the first content event was flushed, zero when none was.
	firstAt time.Time
	// maxGap is the longest wait between two flushed content events, for the request record.
	maxGap time.Duration
	// onFirst runs once, when firstAt is stamped; nil runs nothing.
	// PendingPrefill releases a request's prefill charge here, so its load and these series agree on when the
	// engine had finished the prompt.
	onFirst func()
}

func newStreamTiming(entry time.Time, tenant, model string) *streamTiming {
	return &streamTiming{
		entry: entry,
		first: timeToFirstContent.WithLabelValues(tenant, model),
		gaps:  interChunkGap.WithLabelValues(tenant, model),
	}
}

// start decides, from the committed status and headers, whether this response is a stream worth timing.
//
// A non-streaming JSON completion also holds a "content" key, so the content type is what keeps it out, not the body.
// An upstream error is not a 2xx, so its body is never read as content even when it is an event stream.
// A content-encoded stream is not timed at all, because its bytes are compressed and the scanner would find nothing or a false match in them.
// That happens only when the client asked for compression and nothing else on the path removed its Accept-Encoding, and the series then leave the request out rather than mismeasure it.
func (t *streamTiming) start(code int, h http.Header) {
	if t == nil || code < 200 || code > 299 {
		return
	}
	if contentEncoded(h) {
		t.opaque = true
		return
	}
	t.active = isEventStream(h)
	t.opaque = !t.active
}

// written scans bytes that the client's connection accepted.
func (t *streamTiming) written(b []byte) {
	if t != nil && t.active {
		t.pending += t.scanner.scan(b)
	}
}

// flushed observes every content event that the flush just sent.
//
// Events sent by the same flush reached the client together, so after the first of them each one is observed with a gap of zero.
// That keeps one gap per content event after the first, which is how a client that timestamps each event it parses would count them.
func (t *streamTiming) flushed(now time.Time) {
	if t == nil || t.pending == 0 {
		return
	}
	for ; t.pending > 0; t.pending-- {
		if t.last.IsZero() {
			t.first.Observe(now.Sub(t.entry).Seconds())
			t.firstAt = now
			if t.onFirst != nil {
				t.onFirst()
			}
		} else {
			gap := now.Sub(t.last)
			t.gaps.Observe(gap.Seconds())
			t.maxGap = max(t.maxGap, gap)
		}
		t.last = now
	}
}

// settle observes what was written but never flushed at now, the handler's return, when net/http flushes the rest of the response.
//
// A response that went out without a successful flush is rare on this path, since the reverse proxy flushes after every write, but a writer that cannot flush is one.
// Content left pending after a failed write or flush is not settled, because failed already dropped it.
// Only returnLatency calls it, at the same instant that settles the first byte, so first content can never come out earlier than first byte.
func (t *streamTiming) settle(now time.Time) {
	if t != nil {
		t.flushed(now)
	}
}

// firstContent returns when the first content event reached the client, or end and true when it was written and not yet flushed.
//
// The request record reads it before the handler returns, so it takes its own end instant rather than settling the histograms early.
// A zero time means no content reached the client.
func (t *streamTiming) firstContent(end time.Time) (time.Time, bool) {
	switch {
	case t == nil:
		return time.Time{}, false
	case !t.firstAt.IsZero():
		return t.firstAt, false
	case t.pending > 0:
		return end, true
	}
	return time.Time{}, false
}

// failed stops timing after a write or flush to the client returned an error.
//
// Content still pending never reached the client, so it has no latency to report.
func (t *streamTiming) failed() {
	if t != nil {
		t.active, t.pending = false, 0
	}
}
