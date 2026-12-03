/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// recordedOutcome is what the gateway's status recorder held when the proxy stage returned.
type recordedOutcome struct {
	code     int
	answered bool
}

// informationalGateway serves tryBackends over a real connection, so a 1xx goes on the wire as net/http sends it, and reports what the recorder held.
func informationalGateway(targets []*url.URL) (*httptest.Server, <-chan recordedOutcome) {
	out := make(chan recordedOutcome, 1)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		tryBackends(rec, r, targets, http.DefaultTransport, nil)
		out <- recordedOutcome{code: rec.code, answered: rec.answered}
	}))
	return gw, out
}

// postWithHints sends a chat completion and counts the informational responses the client saw before the final one.
func postWithHints(gwURL string, hints *atomic.Int32) *http.Response {
	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gwURL+"/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	Expect(err).NotTo(HaveOccurred())
	req = req.WithContext(withGot1xx(ctx, hints))
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	Expect(err).NotTo(HaveOccurred())
	return resp
}

// An informational status is not the answer: the final status follows it, and until then the attempt has committed to nothing (review of #739, item 3).
var _ = Describe("an informational status from a backend", func() {
	It("does not commit the attempt or become the recorded status", func() {
		// The head backend sends 103 Early Hints and then dies before any final status.
		dying := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", "</style.css>; rel=preload")
			w.WriteHeader(http.StatusEarlyHints)
			panic(http.ErrAbortHandler)
		}))
		defer dying.Close()
		spare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "spare")
		}))
		defer spare.Close()
		dyingURL, _ := url.Parse(dying.URL)
		spareURL, _ := url.Parse(spare.URL)
		gw, out := informationalGateway([]*url.URL{dyingURL, spareURL})
		defer gw.Close()

		var hints atomic.Int32
		resp := postWithHints(gw.URL, &hints)
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)

		Expect(hints.Load()).To(Equal(int32(1)), "the fixture must really have sent the 103 to the client")
		// The backend may have started on the request, so it is not replayed; the held 502 must still reach the client.
		Expect(resp.StatusCode).To(Equal(http.StatusBadGateway),
			"a 103 latched the attempt as written, so the held error was dropped and net/http sent an empty 200")
		Expect(string(body)).NotTo(ContainSubstring("spare"))
		var got recordedOutcome
		Eventually(out).WithTimeout(5 * time.Second).Should(Receive(&got))
		Expect(got.code).To(Equal(http.StatusBadGateway), "the 103 was published as the request's status")
		Expect(got.answered).To(BeTrue())
	})

	It("keeps its headers out of the final response", func() {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", "</style.css>; rel=preload")
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Del("Link")
			_, _ = io.WriteString(w, "final")
		}))
		defer up.Close()
		upURL, _ := url.Parse(up.URL)
		gw, out := informationalGateway([]*url.URL{upURL})
		defer gw.Close()

		var hints atomic.Int32
		resp := postWithHints(gw.URL, &hints)
		defer func() { _ = resp.Body.Close() }()

		Expect(hints.Load()).To(Equal(int32(1)))
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(resp.Header.Values("Link")).To(BeEmpty(), "the 103's Link header leaked into the 200")
		var got recordedOutcome
		Eventually(out).WithTimeout(5 * time.Second).Should(Receive(&got))
		Expect(got.code).To(Equal(http.StatusOK))
	})

	It("leaves the recorder unanswered until a final status", func() {
		rec := &statusRecorder{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}

		rec.WriteHeader(http.StatusEarlyHints)
		Expect(rec.code).To(Equal(http.StatusOK))
		Expect(rec.answered).To(BeFalse(), "a 103 is not the answer")
		Expect(rec.firstByteAt.IsZero()).To(BeFalse(), "but it is a byte the client got")
	})
})

// withGot1xx counts the informational responses a client receives.
func withGot1xx(ctx context.Context, n *atomic.Int32) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got1xxResponse: func(int, textproto.MIMEHeader) error {
		n.Add(1)
		return nil
	}})
}
