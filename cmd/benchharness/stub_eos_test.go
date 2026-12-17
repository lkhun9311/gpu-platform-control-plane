package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// With eos-after the stub stops a stream the way a real model does when it reaches end-of-sequence, unless the request's
// min_tokens holds it open, as vLLM's does.
// The billing fault cells passed on kind and were not exercised on EKS because the kind stub ran every long stream to
// its full count while vLLM stopped after about 60 tokens with max_tokens 1500, so the fault always landed late.
func TestStubEOSAfterEndsAStreamUnlessMinTokensHoldsItOpen(t *testing.T) {
	var p stubProfile
	if err := p.applyModelPath("stub://profile?tokens=50&ttft-ms=0&itl-ms=0&eos-after=6&usage=request"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(stubMux(p, newStubStats()))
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
	content := func(s string) int { return strings.Count(s, `"content":"x"`) }

	cases := []struct {
		name, extra string
		want        int
	}{
		{"no min_tokens stops at end-of-sequence", `,"max_tokens":50`, 6},
		{"min_tokens below eos-after changes nothing", `,"max_tokens":50,"min_tokens":3`, 6},
		{"min_tokens above eos-after holds the stream to it", `,"max_tokens":50,"min_tokens":20`, 20},
		{"min_tokens above tokens is capped at tokens", `,"max_tokens":80,"min_tokens":80`, 50},
	}
	for _, c := range cases {
		got := post(`{"messages":[{"content":"abcd"}],"stream":true,"stream_options":{"include_usage":true}` + c.extra + `}`)
		if n := content(got); n != c.want {
			t.Errorf("%s: %d content chunks, want %d", c.name, n, c.want)
		}
		if !strings.Contains(got, `"completion_tokens":`) || !strings.HasSuffix(got, "data: [DONE]\n\n") {
			t.Errorf("%s: the stream did not end with its usage and [DONE]: %q", c.name, got[max(0, len(got)-200):])
		}
	}

	for _, uri := range []string{"stub://profile?eos-after=x", "stub://profile?eos-after=-1"} {
		// A valid base profile, so only eos-after can be what refuses it.
		bad := stubProfile{tokens: 8}
		if err := bad.applyModelPath(uri); err == nil {
			if err = bad.validate(); err == nil {
				t.Errorf("%s was accepted", uri)
			}
		}
	}
}

// Without eos-after a stream still runs to its full count whatever min_tokens says, so every existing rehearsal is
// served what it was before.
func TestStubWithoutEOSAfterIgnoresMinTokens(t *testing.T) {
	var p stubProfile
	if err := p.applyModelPath("stub://profile?tokens=9&ttft-ms=0&itl-ms=0"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(stubMux(p, newStubStats()))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"content":"abcd"}],"stream":true,"max_tokens":3,"min_tokens":3}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if n := strings.Count(string(b), `"content":"x"`); n != 9 {
		t.Fatalf("%d content chunks, want the profile's 9", n)
	}
}

// The iteration log reports the steps a shortened response took, not the profile's full count, so a rehearsal that
// reads those lines sees the work the usage chunk reports.
func TestStubEOSAfterLogsTheStepsItServed(t *testing.T) {
	var p stubProfile
	if err := p.applyModelPath("stub://profile?tokens=50&ttft-ms=0&itl-ms=0&eos-after=6"); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "engine.log"))
	if err != nil {
		t.Fatal(err)
	}
	p.iterLog = &stubIterLog{out: f}
	srv := httptest.NewServer(stubMux(p, newStubStats()))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"content":"abcd"}],"stream":true,"max_tokens":50}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "1 generation requests"); n != 5 {
		t.Fatalf("%d generation steps logged for a six-token response, want 5", n)
	}
}
