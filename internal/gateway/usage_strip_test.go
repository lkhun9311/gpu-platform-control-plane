package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	stripContent = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}],\"usage\":null}\n\n"
	stripUsage   = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\n"
	stripDone    = "data: [DONE]\n\n"
)

// A flush that failed beneath the strip writer is reported as failed to the recorder above it.
// Mutation that turns this red: remove usageStripWriter.FlushError, so http.ResponseController takes its Flush and sees no error.
func TestUsageStripWriterReportsAFailedFlush(t *testing.T) {
	timing := newStreamTiming(time.Now(), "strip-flush-tenant", "strip-flush-model")
	rec := &statusRecorder{ResponseWriter: &usageStripWriter{ResponseWriter: failingFlusher{httptest.NewRecorder()}},
		code: http.StatusOK, stream: timing}
	rec.Header().Set("Content-Type", "text/event-stream")
	rec.WriteHeader(http.StatusOK)
	if _, err := rec.Write([]byte(stripContent)); err != nil {
		t.Fatalf("write: %v", err)
	}
	rec.Flush()
	if !rec.writeFailed {
		t.Fatal("a failed flush beneath the strip writer was read as a success")
	}
	if !rec.firstByteAt.IsZero() {
		t.Fatal("a failed flush was stamped as the first byte")
	}
	if n, _ := histSample(timeToFirstContent, "strip-flush-tenant", "strip-flush-model"); n != 0 {
		t.Fatalf("content that never reached the client was observed %d time(s)", n)
	}
}

func stripThrough(t *testing.T, step int, parts ...string) string {
	t.Helper()
	rr := httptest.NewRecorder()
	w := &usageStripWriter{ResponseWriter: rr}
	in := strings.Join(parts, "")
	for i := 0; i < len(in); i += step {
		chunk := in[i:min(i+step, len(in))]
		if n, err := w.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("write %q: %d, %v", chunk, n, err)
		}
	}
	if err := w.end(); err != nil {
		t.Fatal(err)
	}
	return rr.Body.String()
}

// The usage-only chunk is dropped and every other byte passes unchanged, however the stream is split and whichever
// line end it uses.
// Mutations that turn this red: drop any event that mentions usage, or end an event at a single line end.
func TestUsageStripWriterDropsOnlyTheUsageChunk(t *testing.T) {
	for _, nl := range []string{"\n", "\r\n", "\r"} {
		conv := func(s string) string { return strings.ReplaceAll(s, "\n", nl) }
		want := conv(stripContent + stripContent + stripDone)
		for _, step := range []int{1, 3, 7, 1 << 20} {
			if got := stripThrough(t, step, conv(stripContent+stripContent+stripUsage+stripDone)); got != want {
				t.Fatalf("line end %q, step %d:\ngot  %q\nwant %q", nl, step, got, want)
			}
		}
	}
}

// A JSON body passes through untouched, usage included, because the caller of a non-streaming request always gets it.
func TestUsageStripWriterPassesJSON(t *testing.T) {
	body := `{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	if got := stripThrough(t, 5, body); got != body {
		t.Fatalf("got %q", got)
	}
}

// An event longer than the strip writer will hold is passed on as it arrives, whole and in order.
func TestUsageStripWriterPassesALongEvent(t *testing.T) {
	long := "data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("y", maxHeldEvent+100) + "\"}}]}\n\n"
	want := long + stripContent + stripDone
	if got := stripThrough(t, 4096, long, stripContent, stripUsage, stripDone); got != want {
		t.Fatalf("long event: got %d bytes, want %d", len(got), len(want))
	}
}

// A last event with no blank line after it is still delivered.
func TestUsageStripWriterDeliversAnUnterminatedTail(t *testing.T) {
	if got := stripThrough(t, 2, stripContent, "data: [DONE]"); got != stripContent+"data: [DONE]" {
		t.Fatalf("got %q", got)
	}
}
