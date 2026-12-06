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
	want := Reading{InputTokens: 512, OutputTokens: 5, Accuracy: AccuracyEngineFinal}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// A finish_reason ends a stream as well as [DONE] does.
// Mutation that turns this red: treat only [DONE] as the end of a stream.
func TestMeterFinishReasonEndsAStream(t *testing.T) {
	got := feed(contentFrame, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1}}\n\n")
	if got != (Reading{InputTokens: 4, OutputTokens: 1, Accuracy: AccuracyEngineFinal}) {
		t.Fatalf("got %+v", got)
	}
}

// vLLM's continuous_usage_stats puts a running total on every chunk.
// A stream that stops before it ends keeps the last running total as the engine's partial count.
// Mutations that turn this red: add each usage object to the last instead of replacing it, or call a running total
// final.
func TestMeterReplacesCumulativeUsage(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 4; i++ {
		b.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":")
		b.WriteString(string(rune('0' + i)))
		b.WriteString("}}\n\n")
	}
	got := feed(b.String())
	want := Reading{InputTokens: 10, OutputTokens: 4, Accuracy: AccuracyEnginePartial, Incomplete: true}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// A stream cut before its usage chunk reports the complete content events the client got, and no tokens.
// Mutations that turn this red: count an event before its blank line arrives, or report the events as tokens.
func TestMeterCutStreamCountsCompleteEventsNotTokens(t *testing.T) {
	half := contentFrame[:len(contentFrame)/2]
	got := feed(strings.Repeat(contentFrame, 3), half)
	want := Reading{ContentEvents: 3, Accuracy: AccuracyEstimated, Incomplete: true}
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
	if got := m.Reading(); got.ContentEvents != 7 || got.Accuracy != AccuracyEstimated {
		t.Fatalf("got %+v, want 7 estimated", got)
	}
}

// The role frame's empty content and the [DONE] sentinel are not content, and [DONE] ends the stream.
func TestMeterIgnoresEmptyContentAndDone(t *testing.T) {
	got := feed("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n", contentFrame, "data: [DONE]\n\n")
	if got != (Reading{ContentEvents: 1, Accuracy: AccuracyEstimated}) {
		t.Fatalf("got %+v, want 1 event on an ended stream", got)
	}
}

// A non-streaming response is read whole at the end, from its usage object.
func TestMeterJSONBody(t *testing.T) {
	got := feed(`{"choices":[{"message":{"content":"hi"}}],`, `"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`)
	want := Reading{InputTokens: 7, OutputTokens: 2, Accuracy: AccuracyEngineFinal}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// An error body has no usage, a usage object missing a count is not trusted for either, and a count past MaxTokens
// is a broken object rather than a big request.
// Mutation that turns this red: drop the MaxTokens bound from valid.
func TestMeterNoUsage(t *testing.T) {
	for _, body := range []string{
		`{"choices":[{"message":{"content":"hi"}}]}`,
		`{"usage":{"completion_tokens":3}}`,
		`{"usage":{"prompt_tokens":1000000000000000,"completion_tokens":1}}`,
	} {
		if got := feed(body); got != (Reading{Accuracy: AccuracyUnknown}) {
			t.Fatalf("%q: got %+v, want unknown", body, got)
		}
	}
}

// A response with no body, or a JSON body cut inside its object, did not reach its end.
// Mutation that turns this red: report an undecided or unparseable body as whole.
func TestMeterEmptyOrCutJSONBodyIsIncomplete(t *testing.T) {
	for _, body := range []string{"", "   \n", `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tok`} {
		if got := feed(body); got != (Reading{Accuracy: AccuracyUnknown, Incomplete: true}) {
			t.Fatalf("%q: got %+v, want unknown and incomplete", body, got)
		}
	}
}

// An error object from the engine is an error, whether it is the whole JSON body or one event of a stream that then
// sends [DONE].
// Mutation that turns this red: ignore the error member when decoding a chunk or a body.
func TestMeterEngineErrorIsRead(t *testing.T) {
	cases := map[string][]string{
		"json body": {`{"error":{"message":"no","code":500}}`},
		"stream":    {contentFrame, "data: {\"error\":{\"message\":\"engine died\"}}\n\n", "data: [DONE]\n\n"},
	}
	for name, chunks := range cases {
		if got := feed(chunks...); !got.EngineError {
			t.Fatalf("%s: got %+v, want EngineError", name, got)
		}
	}
	// A null error member, which some engines send on every chunk, is not an error.
	got := feed("data: {\"error\":null,\"choices\":[{\"delta\":{\"content\":\"x\"},\"finish_reason\":\"stop\"}]}\n\n")
	if got.EngineError || got.Incomplete {
		t.Fatalf("null error member: got %+v", got)
	}
}

// With several choices, one choice's finish_reason does not end the stream while another is still generating.
// Mutation that turns this red: end the stream on any choice's finish_reason.
func TestMeterMultiChoiceEndsWhenEveryChoiceFinished(t *testing.T) {
	d0 := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n"
	d1 := "data: {\"choices\":[{\"index\":1,\"delta\":{\"content\":\"b\"}}]}\n\n"
	f0 := "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	f1 := "data: {\"choices\":[{\"index\":1,\"delta\":{},\"finish_reason\":\"length\"}]}\n\n"
	u := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n"
	cut := feed(d0, d1, f0, u)
	if !cut.Incomplete || cut.Accuracy != AccuracyEnginePartial {
		t.Fatalf("cut after one of two choices finished: got %+v, want incomplete and engine_partial", cut)
	}
	whole := feed(d0, d1, f0, f1, u)
	if whole.Incomplete || whole.Accuracy != AccuracyEngineFinal {
		t.Fatalf("both choices finished: got %+v, want complete and engine_final", whole)
	}
}

// A tool call's generated arguments are output, so a tool-only stream without usage is not recorded as empty.
// Mutation that turns this red: count only content and reasoning deltas.
func TestMeterCountsToolCallArguments(t *testing.T) {
	ev := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"a\\\"\"}}]}}]}\n\n"
	if got := feed(ev, ev); got.ContentEvents != 2 || got.Accuracy != AccuracyEstimated {
		t.Fatalf("got %+v, want 2 estimated", got)
	}
}

// Bare CR is a valid event-stream line end, and a CRLF split across writes is still one line end.
// Mutation that turns this red: end lines only at LF.
func TestMeterBareCRLineEnds(t *testing.T) {
	cr := strings.ReplaceAll(strings.Repeat(contentFrame, 3)+"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n", "\n", "\r")
	if got := feed(cr); got != (Reading{InputTokens: 4, OutputTokens: 3, Accuracy: AccuracyEngineFinal}) {
		t.Fatalf("bare CR: got %+v", got)
	}
	if got := feed("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\r", "\n\r", "\n"); got.ContentEvents != 1 {
		t.Fatalf("split CRLF: got %+v, want 1", got)
	}
}

// An event with a line too long to keep is skipped up to the blank line that ends it, so its later lines are not
// read as an event of their own; the next event is read as usual.
// Mutation that turns this red: drop only the long line and keep reading the event's other data lines.
func TestMeterSkipsAnOversizedEventWhole(t *testing.T) {
	big := "data: " + strings.Repeat("a", maxEventBytes+10) + "\n"
	if got := feed(big, contentFrame, contentFrame); got.ContentEvents != 1 {
		t.Fatalf("got %+v, want only the event after the oversized one", got)
	}
}
