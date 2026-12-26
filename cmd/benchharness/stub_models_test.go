package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The served revision check reads this list, so it must name what this process was started with and nothing else.
func TestStubModelsNamesWhatItWasStartedWith(t *testing.T) {
	const want = `{"data":[{"id":"chat","object":"model","root":"stub://chat/r2?tokens=8","revision":"abc"}],"object":"list"}` + "\n"
	mux := stubMux(stubProfile{model: "chat", modelPath: "stub://chat/r2?tokens=8", revision: "abc", tokens: 1}, newStubStats())
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rr.Code != http.StatusOK || rr.Body.String() != want {
		t.Fatalf("GET /v1/models = %d %s, want 200 %s", rr.Code, rr.Body.String(), want)
	}
}
