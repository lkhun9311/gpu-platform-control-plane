package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The wrong-answers rehearsal tells two models apart by their answers alone, so the stub's answer has to name its model.
func TestStubSaysItsModelInEveryAnswer(t *testing.T) {
	var p stubProfile
	if err := p.applyModelPath("stub://profile/old?tokens=50&ttft-ms=0&itl-ms=0&say=old"); err != nil {
		t.Fatal(err)
	}
	mux := stubMux(p, newStubStats())
	ask := func(maxTokens string) string {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"max_tokens":`+maxTokens+`,"messages":[{"role":"user","content":"hi"}]}`)))
		return w.Body.String()
	}
	first, second := ask("3"), ask("90")
	if n := strings.Count(first, `"content":"old "`); n != 3 {
		t.Fatalf("a request for 3 tokens got %d chunks that say old: %s", n, first)
	}
	if n := strings.Count(second, `"content":"old "`); n != 50 {
		t.Fatalf("a request for more than the profile's 50 tokens got %d", n)
	}
	if strings.Count(first, `"finish_reason":"length"`) != 1 {
		t.Fatalf("the last chunk of a capped answer does not say length: %s", first)
	}
	id := func(body string) string { return strings.SplitN(strings.SplitN(body, `"id":"`, 2)[1], `"`, 2)[0] }
	if id(first) == id(second) {
		t.Fatalf("two answers carry the same id %s, so a joined stream would look like one", id(first))
	}
	if strings.Count(first, id(first)) != 3 {
		t.Fatalf("not every chunk of one answer carries its id: %s", first)
	}
}

func TestStubRefusesASayThatIsNoWord(t *testing.T) {
	for _, uri := range []string{"stub://p?say=", "stub://p?say=Old", "stub://p?say=a%20b"} {
		var p stubProfile
		if err := p.applyModelPath(uri); err == nil {
			t.Errorf("%s was accepted", uri)
		}
	}
}
