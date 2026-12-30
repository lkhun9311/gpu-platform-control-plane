package usage

import (
	"fmt"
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

// A running count is the whole request's only when the request has one choice and nothing failed after it.
// vLLM counts each choice by itself on its own chunks, and it can end a failed stream with an error event and [DONE].
// A stream that ended either way without the usage chunk keeps the count as the lower bound it is.
// So does one whose finish came in an event that was too long to read or carried no count, whether or not it showed text.
// Mutations that turn this red: call the running count of two choices final, that of a stream that failed, or that of one whose finish carried no count.
func TestMeterRunningCountIsFinalOnlyForAWholeRequest(t *testing.T) {
	chunk := func(index, n int, finish string) string {
		return fmt.Sprintf("data: {\"choices\":[{\"index\":%d,\"delta\":{\"content\":\"x\"},\"finish_reason\":%s}],"+
			"\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":%d}}\n\n", index, finish, n)
	}
	const done = "data: [DONE]\n\n"
	const failed = "data: {\"error\":{\"message\":\"engine died\"}}\n\n"
	const whole = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":9}}\n\n"
	const stop = `"stop"`
	const plain = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":\"stop\"}]}\n\n"
	const ids = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"token_ids\":[42],\"finish_reason\":\"stop\"}]}\n\n"
	const broken = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":42},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n"
	const odd = "data: {\"choices\":{\"index\":0},\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":6}}\n\n"
	long := "data: " + strings.Repeat("a", maxEventBytes+10) + "\n\n"
	split := "data: " + strings.Repeat("a", maxEventBytes-10) + "\ndata: " + strings.Repeat("a", 20) + "\n\n"
	for name, c := range map[string]struct {
		choices  int
		stream   string
		accuracy string
		output   int64
	}{
		"one choice, cut after its finish":       {1, chunk(0, 1, "null") + chunk(0, 2, stop), AccuracyEngineFinal, 2},
		"one choice, cut before its finish":      {1, chunk(0, 1, "null") + chunk(0, 2, "null"), AccuracyEnginePartial, 2},
		"one choice, failed and then ended":      {1, chunk(0, 1, "null") + failed + done, AccuracyEnginePartial, 1},
		"one choice, its finish too long":        {1, chunk(0, 1, "null") + long + done, AccuracyEnginePartial, 1},
		"one choice, its finish long in parts":   {1, chunk(0, 1, "null") + split + done, AccuracyEnginePartial, 1},
		"one choice, its finish without a count": {1, chunk(0, 1, "null") + plain + done, AccuracyEnginePartial, 1},
		"one choice, its finish only token ids":  {1, chunk(0, 7, "null") + ids + done, AccuracyEnginePartial, 7},
		"one choice, its finish unreadable":      {1, chunk(0, 1, "null") + broken + done, AccuracyEnginePartial, 5},
		"two choices, one unreadable":            {2, chunk(0, 5, stop) + broken + done, AccuracyEnginePartial, 5},
		"choices that are no array":              {2, chunk(0, 5, stop) + odd + done, AccuracyEnginePartial, 6},
		"one choice, ended with no finish":       {1, chunk(0, 1, "null") + done, AccuracyEnginePartial, 1},
		"one choice, counted after a long event": {1, chunk(0, 1, "null") + long + chunk(0, 3, stop) + done, AccuracyEngineFinal, 3},
		"two choices, cut after both finished":   {2, chunk(0, 5, stop) + chunk(1, 4, stop), AccuracyEnginePartial, 4},
		"two choices, ended without a total":     {2, chunk(0, 5, stop) + chunk(1, 4, stop) + done, AccuracyEnginePartial, 4},
		"two choices, ended with the total":      {2, chunk(0, 5, stop) + chunk(1, 4, stop) + whole + done, AccuracyEngineFinal, 9},
		"unknown choices, ended without a total": {0, chunk(0, 5, stop) + done, AccuracyEnginePartial, 5},
	} {
		var m Meter
		m.ExpectChoices(c.choices)
		m.Write([]byte(c.stream))
		if got := m.Reading(); got.Accuracy != c.accuracy || got.OutputTokens != c.output || got.InputTokens != 10 {
			t.Errorf("%s: got %+v, want %s of %d", name, got, c.accuracy, c.output)
		}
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
	// A null or false error member, which some engines send on every chunk, is not an error.
	// Mutation that turns this red: treat any non-null error member as an error.
	for _, v := range []string{"null", "false", `""`} {
		got := feed("data: {\"error\":" + v + ",\"choices\":[{\"delta\":{\"content\":\"x\"},\"finish_reason\":\"stop\"}]}\n\n")
		if got.EngineError || got.Incomplete {
			t.Fatalf("error member %s: got %+v", v, got)
		}
	}
}

// vLLM told to stop ends its streams with finish_reason "abort", its usage object and [DONE].
// The frames are those of an EKS run of 2026-12-13, where eight such streams were recorded as completed.
// The count is the engine's own and stays final, and only the answer is not whole.
// Mutations that turn this red: read abort as any other finish_reason, or lower the accuracy of an aborted stream.
func TestMeterAbortedStreamKeepsItsCountAndIsNotWhole(t *testing.T) {
	abort := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"\"},\"logprobs\":null,\"finish_reason\":\"abort\",\"stop_reason\":null}]}\n\n"
	counted := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":30,\"total_tokens\":210,\"completion_tokens\":180}}\n\n"
	done := "data: [DONE]\n\n"
	got := feed(contentFrame, abort, counted, done)
	want := Reading{InputTokens: 30, OutputTokens: 180, Accuracy: AccuracyEngineFinal, EngineAborted: true}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	// Without the usage object the abort proves no count, so the content stays an estimate.
	if got := feed(contentFrame, abort, done); got.Accuracy != AccuracyEstimated || !got.EngineAborted {
		t.Fatalf("an abort without usage: got %+v", got)
	}
	// A whole JSON body says it the same way.
	body := `{"choices":[{"index":0,"finish_reason":"%s"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`
	if got := feed(fmt.Sprintf(body, "abort")); !got.EngineAborted || got.Accuracy != AccuracyEngineFinal {
		t.Fatalf("an aborted body: got %+v", got)
	}
	if got := feed(fmt.Sprintf(body, "stop")); got.EngineAborted {
		t.Fatalf("a finished body: got %+v", got)
	}
}

// An error body that also carries the engine's usage keeps the counts, as a failed stream does.
// Mutation that turns this red: return at the error before reading usage.
func TestMeterJSONErrorKeepsUsage(t *testing.T) {
	got := feed(`{"error":{"message":"cut"},"usage":{"prompt_tokens":9,"completion_tokens":4}}`)
	want := Reading{InputTokens: 9, OutputTokens: 4, Accuracy: AccuracyEngineFinal, EngineError: true}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// A whole JSON body whose usage has the wrong type is whole: its tokens are unknown, but it is not incomplete, and an
// error beside it still counts.
// Mutation that turns this red: judge completeness by decoding the usage fields.
func TestMeterWholeJSONWithBadUsageIsNotIncomplete(t *testing.T) {
	if got := feed(`{"choices":[],"usage":{"prompt_tokens":"9","completion_tokens":4}}`); got != (Reading{Accuracy: AccuracyUnknown}) {
		t.Fatalf("bad usage type: got %+v, want unknown and complete", got)
	}
	if got := feed(`{"error":{"message":"no"},"usage":{"prompt_tokens":"9"}}`); got != (Reading{Accuracy: AccuracyUnknown, EngineError: true}) {
		t.Fatalf("error beside bad usage: got %+v, want an engine error", got)
	}
	// In a stream, a chunk with a bad usage type still carries its error and its finish_reason.
	got := feed("data: {\"error\":{\"message\":\"x\"},\"usage\":{\"prompt_tokens\":\"1\"},\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	if !got.EngineError || got.Incomplete {
		t.Fatalf("stream chunk with bad usage: got %+v", got)
	}
}

// A request for n=2 whose stream finished choice 0 and closed before choice 1 appeared did not complete.
// Mutation that turns this red: ignore ExpectChoices when judging the end of a stream.
func TestMeterExpectedChoicesMustAllFinish(t *testing.T) {
	var m Meter
	m.ExpectChoices(2)
	m.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":\"stop\"}]}\n\n"))
	if got := m.Reading(); !got.Incomplete {
		t.Fatalf("one of two requested choices finished: got %+v, want incomplete", got)
	}
	m.Write([]byte("data: {\"choices\":[{\"index\":1,\"delta\":{\"content\":\"b\"},\"finish_reason\":\"stop\"}]}\n\n"))
	if got := m.Reading(); got.Incomplete {
		t.Fatalf("both requested choices finished: got %+v, want complete", got)
	}
}

// A backend that sends more choice indices than the meter tracks ends its stream only with [DONE].
// Mutation that turns this red: drop the maxChoices bound.
func TestMeterBoundsTrackedChoices(t *testing.T) {
	var m Meter
	m.ExpectChoices(maxChoices + 1)
	for i := 0; i <= maxChoices; i++ {
		m.Write([]byte(fmt.Sprintf("data: {\"choices\":[{\"index\":%d,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", i)))
	}
	if len(m.finished) != 0 {
		t.Fatalf("tracked %d choices for a request past the bound of %d", len(m.finished), maxChoices)
	}
	if got := m.Reading(); !got.Incomplete {
		t.Fatalf("more choices than tracked and no [DONE]: got %+v, want incomplete", got)
	}
	m.Write([]byte("data: [DONE]\n\n"))
	if got := m.Reading(); got.Incomplete {
		t.Fatalf("[DONE] after too many choices: got %+v, want complete", got)
	}
}

// A count the gateway could not read leaves only [DONE] to end the stream, and an index outside the requested range
// cannot stand in for a requested choice.
// Mutations that turn this red: treat an unknown count as one choice, or count any index toward the requested ones.
func TestMeterUnknownCountAndOutOfRangeIndex(t *testing.T) {
	var unknown Meter
	unknown.ExpectChoices(0)
	unknown.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
	if got := unknown.Reading(); !got.Incomplete {
		t.Fatalf("unknown choice count without [DONE]: got %+v, want incomplete", got)
	}
	var two Meter
	two.ExpectChoices(2)
	two.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"choices\":[{\"index\":2,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
	if got := two.Reading(); !got.Incomplete {
		t.Fatalf("n=2 with indices 0 and 2 finished: got %+v, want incomplete", got)
	}
}

// With n=2, a finish marker whose index is null or absent names no choice, so it cannot complete choice 0.
// Mutations that turn this red: read a null index as 0, or let an absent index name choice 0 whatever n is.
func TestMeterUnidentifiedFinishDoesNotCompleteAChoice(t *testing.T) {
	for _, idx := range []string{`"index":null,`, ``} {
		var m Meter
		m.ExpectChoices(2)
		m.Write([]byte("data: {\"choices\":[{" + idx + "\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: {\"choices\":[{\"index\":1,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		if got := m.Reading(); !got.Incomplete {
			t.Fatalf("finish with %q and index 1, n=2: got %+v, want incomplete", idx, got)
		}
	}
}

// A JSON body too large to buffer is still read as cut when it does not end with its closing brace.
// Mutation that turns this red: report an oversized body as whole whatever its last byte.
func TestMeterOversizedJSONBodyCutIsIncomplete(t *testing.T) {
	big := `{"choices":[{"message":{"content":"` + strings.Repeat("x", maxJSONBody) + `"}}]}`
	if got := feed(big[:len(big)-10]); !got.Incomplete {
		t.Fatalf("oversized body cut mid-string: got %+v, want incomplete", got)
	}
	if got := feed(big, "\n"); got.Incomplete {
		t.Fatalf("oversized whole body: got %+v, want complete", got)
	}
	// Cut right after an inner closing brace, the body ends in '}' but its outer object never closed.
	// Mutation that turns this red: judge an oversized body by its last byte.
	if got := feed(big[:len(big)-2]); !got.Incomplete {
		t.Fatalf("oversized body cut after an inner brace: got %+v, want incomplete", got)
	}
	// The part buffered before the bound was crossed counts toward the nesting too.
	// Mutation that turns this red: follow the nesting only from the write that crossed the bound.
	if got := feed(big[:100], big[100:]); got.Incomplete {
		t.Fatalf("oversized whole body in two writes: got %+v, want complete", got)
	}
	// A brace inside a string does not close anything.
	quoted := `{"choices":[{"message":{"content":"` + strings.Repeat("}", maxJSONBody) + `"}}]}`
	if got := feed(quoted); got.Incomplete {
		t.Fatalf("oversized whole body with braces in a string: got %+v, want complete", got)
	}
}

// A malformed choice index loses only that choice's finish marker; the content, the error and the usage beside it
// are still read.
// Mutations that turn this red: decode the index as an int with the rest of the choice, or decode the choices in one
// typed struct with the error and usage.
func TestMeterMalformedIndexKeepsTheRestOfTheChunk(t *testing.T) {
	got := feed("data: {\"error\":{\"message\":\"x\"},\"choices\":[{\"index\":\"0\",\"delta\":{\"content\":\"a\"},\"finish_reason\":\"stop\"}]}\n\n")
	want := Reading{ContentEvents: 1, Accuracy: AccuracyEstimated, Incomplete: true, EngineError: true}
	if got != want {
		t.Fatalf("malformed index: got %+v, want %+v", got, want)
	}
	got = feed("data: {\"error\":{\"message\":\"x\"},\"choices\":\"garbage\",\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\n")
	want = Reading{InputTokens: 3, OutputTokens: 1, Accuracy: AccuracyEnginePartial, Incomplete: true, EngineError: true}
	if got != want {
		t.Fatalf("malformed choices: got %+v, want %+v", got, want)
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
	feed2 := func(chunks ...string) Reading {
		var m Meter
		m.ExpectChoices(2)
		for _, c := range chunks {
			m.Write([]byte(c))
		}
		return m.Reading()
	}
	cut := feed2(d0, d1, f0, u)
	if !cut.Incomplete || cut.Accuracy != AccuracyEnginePartial {
		t.Fatalf("cut after one of two choices finished: got %+v, want incomplete and engine_partial", cut)
	}
	whole := feed2(d0, d1, f0, f1, u)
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
