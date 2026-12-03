package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// With usage=request the stub sends the usage chunk only to a request that asked for it, as vLLM does, and its
// stats count exactly what it wrote, which is what the usage ledger's rehearsal compares against.
func TestStubUsageOnRequest(t *testing.T) {
	var p stubProfile
	if err := p.applyModelPath("stub://profile?tokens=3&ttft-ms=0&itl-ms=0&usage=request"); err != nil {
		t.Fatal(err)
	}
	stats := newStubStats()
	srv := httptest.NewServer(stubMux(p, stats))
	defer srv.Close()
	post := func(body string) string {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	asked := post(`{"messages":[{"content":"abcdefgh"}],"stream":true,"stream_options":{"include_usage":true}}`)
	// The prompt count is the stub's resolver's, whatever it is; what matters is that the stats sum what was sent.
	prompt := stubPromptTokens(len("abcdefgh"))
	if !strings.Contains(asked, fmt.Sprintf(`"usage":{"prompt_tokens":%d,"completion_tokens":3}`, prompt)) {
		t.Fatalf("no usage chunk for a request that asked: %s", asked)
	}
	if plain := post(`{"messages":[{"content":"abcdefgh"}],"stream":true}`); strings.Contains(plain, "usage") {
		t.Fatalf("a usage chunk for a request that did not ask: %s", plain)
	}
	snap := stats.snapshot()
	if snap.ContentTokensSent != 6 || snap.UsagePromptTokens != int64(prompt) || snap.UsageCompletionTokens != 3 {
		t.Fatalf("stats %+v", snap)
	}
	if err := p.applyModelPath("stub://profile?usage=always"); err == nil {
		t.Fatal("usage=always was accepted")
	}
}
