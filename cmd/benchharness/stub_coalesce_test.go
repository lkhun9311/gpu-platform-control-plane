package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A response of at most coalesceUpTo tokens leaves in one content frame, as a stream that falls behind delivers a
// whole short answer; the usage chunk still counts every token, which is what the reproduction's served rule reads.
// The rehearsal uses it so a single-frame contender goes through the runner and the scorer end to end.
func TestStubCoalescesAShortAnswerIntoOneContentFrame(t *testing.T) {
	p := stubProfile{tokensFromRequest: true, usageOnRequest: true, coalesceUpTo: 16}
	srv := httptest.NewServer(stubMux(p, newStubStats()))
	defer srv.Close()
	post := func(maxTokens string) string {
		body := `{"messages":[{"content":"abcd"}],"stream":true,"max_tokens":` + maxTokens +
			`,"stream_options":{"include_usage":true}}`
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	short := post("16")
	if n := strings.Count(short, `"content":`); n != 1 {
		t.Fatalf("a 16-token answer came in %d content frames, want 1: %s", n, short)
	}
	if !strings.Contains(short, `"content":"`+strings.Repeat("x", 16)+`"`) || !strings.Contains(short, `"completion_tokens":16`) {
		t.Fatalf("the one frame does not carry all 16 tokens with their usage: %s", short)
	}
	if n := strings.Count(post("64"), `"content":`); n != 64 {
		t.Fatalf("a 64-token answer came in %d content frames, want 64", n)
	}
}
