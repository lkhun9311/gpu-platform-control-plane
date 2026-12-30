package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onsi/gomega"
)

// rewriteCases are bodies whose text an encoder could spell longer than the caller did.
// Each has the correlation field, a caller priority and a stream_options object, so every rewrite has work to do.
func rewriteCases() map[string]string {
	wrap := func(text string) string {
		return `{"model":"m","gpuaas_correlation_id":"c1","priority":-5,"stream":true,` +
			`"stream_options":{"include_usage":false,"note":"` + text + `"},` +
			`"messages":[{"role":"user","content":"` + text + `"}]}`
	}
	return map[string]string{
		"markup characters":      wrap(strings.Repeat("<>&", 4<<10)),
		"line separators":        wrap(strings.Repeat("\u2028\u2029", 4<<10)),
		"escapes already there":  wrap(strings.Repeat(`\u003c\n\"\\`, 4<<10)),
		"text outside the ASCII": wrap(strings.Repeat("한글 é 😀", 4<<10)),
		"spaced out":             strings.ReplaceAll(wrap("plain"), ",", " ,\n\t"),
	}
}

func rewindable(t *testing.T, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
	return r
}

func rewrittenBody(t *testing.T, r *http.Request) []byte {
	t.Helper()
	rc, err := r.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if r.ContentLength != int64(len(out)) {
		t.Fatalf("ContentLength %d, body %d bytes", r.ContentLength, len(out))
	}
	return out
}

func decoded(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("the body is not JSON: %v", err)
	}
	return v
}

// Every rewrite of the request body keeps its length within the body it replaced plus the one field it sets, and
// changes no value but that field's.
// Mutation that turns this red: encode the rewritten body with json.Marshal.
func TestARewriteKeepsTheBodyWithinItsOriginalLengthAndMeaning(t *testing.T) {
	rewrites := []struct {
		name string
		// adds is the most bytes the rewrite may add: the field it sets, its separator and nothing else.
		adds int
		do   func(*http.Request) error
		want func(map[string]any)
	}{
		{"strip the correlation field", 0, stripCorrelation, func(m map[string]any) { delete(m, CorrelationField) }},
		{"strip the caller's priority", 0, stripEnginePriority, func(m map[string]any) { delete(m, "priority") }},
		{"bind the tier's priority", len(`"priority":1,`),
			func(r *http.Request) error { _, err := bindEnginePriority(r, tierStandard); return err },
			func(m map[string]any) { m["priority"] = float64(standardEnginePriority) }},
		{"ask the engine for usage", len(`"stream_options":{"include_usage":true},`),
			func(r *http.Request) error { return (&usageTrace{}).requestUsage(r, RequestMeta{Stream: true}, false) },
			func(m map[string]any) {
				opts, _ := m["stream_options"].(map[string]any)
				if opts == nil {
					opts = map[string]any{}
				}
				opts["include_usage"] = true
				m["stream_options"] = opts
			}},
	}
	for name, body := range rewriteCases() {
		for _, rw := range rewrites {
			t.Run(rw.name+"/"+name, func(t *testing.T) {
				r := rewindable(t, body)
				if err := rw.do(r); err != nil {
					t.Fatal(err)
				}
				out := rewrittenBody(t, r)
				if len(out) > len(body)+rw.adds {
					t.Errorf("the rewritten body is %d bytes, the body it replaced %d, and the rewrite may add %d", len(out), len(body), rw.adds)
				}
				want := decoded(t, []byte(body))
				rw.want(want)
				if got := decoded(t, out); !reflect.DeepEqual(got, want) {
					t.Errorf("the rewrite changed what the body means")
				}
			})
		}
	}
}

// A body without stream_options gains exactly that field, and no rewrite adds more than its allowance says.
func TestAskingForUsageAddsOnlyItsField(t *testing.T) {
	body := `{"messages":[{"content":"<&>","role":"user"}],"model":"m","stream":true}`
	r := rewindable(t, body)
	if err := (&usageTrace{}).requestUsage(r, RequestMeta{Stream: true}, false); err != nil {
		t.Fatal(err)
	}
	want := `{"messages":[{"content":"<&>","role":"user"}],"model":"m","stream":true,"stream_options":{"include_usage":true}}`
	if got := string(rewrittenBody(t, r)); got != want {
		t.Errorf("rewritten body:\n got %s\nwant %s", got, want)
	}
}

// A field name is the one part of the body a rewrite spells again from its decoded form.
// A name whose spelling could come out longer is refused when the body is read, so no rewrite can lengthen a body.
// Mutation that turns this red: accept every field name.
func TestAFieldNameARewriteWouldLengthenIsRefused(t *testing.T) {
	for name, key := range map[string]string{
		"a line separator":          "a\u2028b",
		"a paragraph separator":     "a\u2029b",
		"bytes that are not UTF-8":  "a\xffb",
		"the replacement character": "a\ufffdb",
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"model":"m","` + key + `":1,"messages":[]}`
			_, _, err := readRequestMeta(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)), false)
			if err == nil {
				t.Fatalf("a body with the field name %q was accepted", key)
			}
		})
	}
	// The names inside stream_options are spelled again too, when the gateway asks the engine for usage.
	nested := `{"model":"m","stream":true,"stream_options":{"a\u2028b":1},"messages":[]}`
	nested = strings.ReplaceAll(nested, `\u2028`, "\u2028")
	if _, _, err := readRequestMeta(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(nested)), false); err == nil {
		t.Fatal("a stream_options name with a line separator was accepted")
	}
	// The same characters are ordinary text in a value, and a name with markup characters is spelled as it came.
	body := `{"model":"m","<&>":"\u2028 \ufffd","messages":[{"role":"user","content":"a\u2028b"}]}`
	if _, _, err := readRequestMeta(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)), false); err != nil {
		t.Fatalf("a body with those characters only in values was refused: %v", err)
	}
}

// What a held request is charged, what it keeps while it waits and what its engine is sent are one length.
// Mutation that turns this red: charge the hold with the length the body had before the correlation field was removed.
func TestAHeldRequestIsChargedTheBytesItKeepsAndSends(t *testing.T) {
	var mu sync.Mutex
	received := map[string]int{}
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		who := "second"
		if bytes.Contains(b, []byte("first")) {
			who = "first"
		}
		mu.Lock()
		received[who] = len(b)
		mu.Unlock()
		if who == "first" {
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer up.Close()
	// The server helper asserts with Gomega, which a plain test must be registered with.
	gomega.RegisterTestingT(t)
	admitter := newSerialPrefillAdmitter(10 * time.Second)
	s := newAdmissionServer(up.URL, tierStandard, AdmissionOff, offAdmitter{})
	s.SetAdmitter(AdmissionSerialPrefill, admitter)
	h := s.Handler()

	post := func(body string) chan int {
		done := make(chan int, 1)
		go func() {
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, authedRequest(body))
			done <- rr.Code
		}()
		return done
	}
	first := post(`{"model":"` + testModel + `","messages":[{"role":"user","content":"first"}]}`)
	waitUntil(t, "the first request to reach the engine", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return received["first"] > 0
	})
	sent := `{"model":"` + testModel + `","gpuaas_correlation_id":"c1","messages":[{"role":"user","content":"` + strings.Repeat("<&>", 8<<10) + `"}]}`
	second := post(sent)
	var charged int64
	waitUntil(t, "the second request to be held", func() bool {
		b := s.holds()
		b.mu.Lock()
		defer b.mu.Unlock()
		charged = b.total.bytes
		return b.total.requests == 1
	})
	close(release)
	for _, done := range []chan int{first, second} {
		select {
		case code := <-done:
			if code != http.StatusOK {
				t.Fatalf("status %d", code)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a request did not finish")
		}
	}
	mu.Lock()
	got := received["second"]
	mu.Unlock()
	if charged != int64(got) {
		t.Errorf("the hold was charged %d bytes and the engine was sent %d", charged, got)
	}
	if got > len(sent) {
		t.Errorf("the engine was sent %d bytes for a body of %d", got, len(sent))
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Apart from the escapes it leaves out, the object is spelled exactly as json.Marshal spells it, names in order.
func TestEncodeFieldsDiffersFromMarshalOnlyByEscapes(t *testing.T) {
	for name, body := range rewriteCases() {
		if name == "markup characters" || name == "line separators" {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &fields); err != nil {
			t.Fatal(err)
		}
		fields["absent"] = nil
		want, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		got, err := encodeFields(fields)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s:\n got %s\nwant %s", name, got[:min(len(got), 200)], want[:min(len(want), 200)])
		}
	}
}

// metaAdmitter admits everything and keeps the request it was asked about.
type metaAdmitter struct {
	mu   sync.Mutex
	seen RequestMeta
}

func (m *metaAdmitter) Admit(_ context.Context, meta RequestMeta, _ *BackendRef, _, _ string) (bool, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seen = meta
	return true, ""
}

// The correlation field is taken out of the body, and the request does not carry its text into admission either.
// So the length admission is given is all of the caller's body that the request still keeps.
// Mutation that turns this red: leave the correlation text in the request after it has been read.
func TestAdmissionIsGivenARequestThatKeepsOnlyTheBodyItIsChargedFor(t *testing.T) {
	gomega.RegisterTestingT(t)
	var sent atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent.Store(int64(len(b)))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer up.Close()
	admitter := &metaAdmitter{}
	s := newAdmissionServer(up.URL, tierStandard, AdmissionStaticCap, admitter)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","gpuaas_correlation_id":"`+strings.Repeat("c", 64<<10)+
		`","messages":[{"role":"user","content":"hi"}]}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if admitter.seen.Correlation != "" {
		t.Errorf("admission was given a request that still keeps %d bytes of correlation text", len(admitter.seen.Correlation))
	}
	if got := sent.Load(); admitter.seen.BodyBytes != got || got == 0 {
		t.Errorf("admission was told %d bytes and the engine was sent %d", admitter.seen.BodyBytes, got)
	}
}
