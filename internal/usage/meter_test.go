package usage

import (
	"strings"
	"testing"
)

const contentFrame = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"

func feed(chunks ...string) Reading {
	var m Meter
	for _, c := range chunks {
		m.Write([]byte(c))
	}
	return m.Reading()
}

// A stream that ran to its end carries the engine's usage chunk, and the engine's count is what is recorded.
func TestMeterCompletedStreamUsesEngineUsage(t *testing.T) {
	got := feed(strings.Repeat(contentFrame, 5),
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":512,\"completion_tokens\":5}}\n\n", "data: [DONE]\n\n")
	want := Reading{InputTokens: 512, OutputTokens: 5, Source: SourceEngine}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// vLLM's continuous_usage_stats puts a running total on every chunk.
// Mutation that turns this red: add each usage object to the last instead of replacing it.
func TestMeterReplacesCumulativeUsage(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 4; i++ {
		b.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":")
		b.WriteString(string(rune('0' + i)))
		b.WriteString("}}\n\n")
	}
	got := feed(b.String(), "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4}}\n\n")
	want := Reading{InputTokens: 10, OutputTokens: 4, Source: SourceEngine}
	if got != want {
		t.Fatalf("got %+v, want %+v: cumulative usage was summed", got, want)
	}
}

// A stream cut before its usage chunk is billed for the complete content events the client got, and no more.
// Mutations that turn this red: count an event before its blank line arrives, or report zero when no usage came.
func TestMeterCutStreamCountsCompleteEvents(t *testing.T) {
	half := contentFrame[:len(contentFrame)/2]
	got := feed(strings.Repeat(contentFrame, 3), half)
	want := Reading{OutputTokens: 3, Source: SourceCounted}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// Events split anywhere across writes, and CRLF line ends, still count once each.
func TestMeterSplitWritesAndCRLF(t *testing.T) {
	stream := strings.ReplaceAll(strings.Repeat(contentFrame, 7), "\n", "\r\n")
	var m Meter
	for i := 0; i < len(stream); i += 3 {
		m.Write([]byte(stream[i:min(i+3, len(stream))]))
	}
	if got := m.Reading(); got.OutputTokens != 7 || got.Source != SourceCounted {
		t.Fatalf("got %+v, want 7 counted", got)
	}
}

// The role frame's empty content and the [DONE] sentinel are not tokens.
func TestMeterIgnoresEmptyContentAndDone(t *testing.T) {
	got := feed("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n", contentFrame, "data: [DONE]\n\n")
	if got.OutputTokens != 1 {
		t.Fatalf("got %+v, want 1", got)
	}
}

// A non-streaming response is read whole at the end, from its usage object.
func TestMeterJSONBody(t *testing.T) {
	got := feed(`{"choices":[{"message":{"content":"hi"}}],`, `"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`)
	want := Reading{InputTokens: 7, OutputTokens: 2, Source: SourceEngine}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// An error body has no usage, and a usage object missing a count is not trusted for either.
func TestMeterNoUsage(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"no"}}`,
		`{"usage":{"completion_tokens":3}}`,
		"",
	} {
		if got := feed(body); got != (Reading{Source: SourceNone}) {
			t.Fatalf("%q: got %+v, want nothing", body, got)
		}
	}
}

// A tool call's generated arguments are output, so a tool-only stream without usage is not billed as empty.
// Mutation that turns this red: count only content and reasoning deltas.
func TestMeterCountsToolCallArguments(t *testing.T) {
	ev := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"a\\\"\"}}]}}]}\n\n"
	if got := feed(ev, ev); got.OutputTokens != 2 || got.Source != SourceCounted {
		t.Fatalf("got %+v, want 2 counted", got)
	}
}

// Bare CR is a valid event-stream line end, and a CRLF split across writes is still one line end.
// Mutation that turns this red: end lines only at LF.
func TestMeterBareCRLineEnds(t *testing.T) {
	cr := strings.ReplaceAll(strings.Repeat(contentFrame, 3)+"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":3}}\n\n", "\n", "\r")
	if got := feed(cr); got != (Reading{InputTokens: 4, OutputTokens: 3, Source: SourceEngine}) {
		t.Fatalf("bare CR: got %+v", got)
	}
	if got := feed("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\r", "\n\r", "\n"); got.OutputTokens != 1 {
		t.Fatalf("split CRLF: got %+v, want 1", got)
	}
}
