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

package console

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	chatPath   = "/api/v1/playground/chat"
	modelsPath = "/api/v1/playground/models"
	teamKey    = "gateway-key-of-team-a"
	aChat      = `{"tenant":"team-a","model":"small","messages":[{"role":"user","content":"hello"}]}`
	aPiece     = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	theEnd     = "data: [DONE]\n\n"
	waitAtMost = 5 * time.Second
)

// sentChat is a chat as the gateway got it.
type sentChat struct {
	header http.Header
	body   map[string]any
}

// fakeGateway answers for team-a's key only, as the gateway does.
type fakeGateway struct {
	*httptest.Server
	// owner is whose key the gateway says teamKey is.
	owner string
	// answer writes the reply to a chat; it gets the request's context, which ends when the console hangs up.
	answer func(ctx context.Context, w http.ResponseWriter)
	sent   chan sentChat
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	g := &fakeGateway{owner: "team-a", sent: make(chan sentChat, 16), answer: func(_ context.Context, w http.ResponseWriter) {
		stream(w, aPiece, theEnd)
	}}
	mux := http.NewServeMux()
	known := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") == "Bearer "+teamKey {
			return true
		}
		http.Error(w, `{"error":{"code":"unauthorized","message":"a valid API key is required"}}`, http.StatusUnauthorized)
		return false
	}
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		if known(w, r) {
			writeJSON(w, map[string]any{"data": []map[string]string{{"id": "small", "owned_by": g.owner}}})
		}
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if !known(w, r) {
			return
		}
		c := sentChat{header: r.Header.Clone()}
		if err := json.NewDecoder(r.Body).Decode(&c.body); err != nil {
			t.Error(err)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		g.sent <- c
		g.answer(r.Context(), w)
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

func stream(w http.ResponseWriter, pieces ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, p := range pieces {
		_, _ = io.WriteString(w, p)
		w.(http.Flusher).Flush()
	}
}

// newChatRig is a signed-in tenant user whose tenant has a key.
func newChatRig(t *testing.T) (*rig, *fakeGateway, string) {
	t.Helper()
	g, keys := newFakeGateway(t), t.TempDir()
	if err := os.WriteFile(filepath.Join(keys, "team-a"), []byte(teamKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRig(t, func(c *Config) { c.GatewayURL, c.GatewayKeysDir = g.URL, keys })
	r.signIn(tenantUser)
	return r, g, keys
}

// open sends a chat and returns while its reply may still be streaming.
func (r *rig) open(ctx context.Context, body string, header map[string]string) *http.Response {
	r.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url+chatPath, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set(csrfHeader, r.page)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := r.client.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

func (r *rig) chat(body string) (*http.Response, string) {
	r.t.Helper()
	res := r.open(r.t.Context(), body, nil)
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return res, string(raw)
}

func (r *rig) expectFault(body string, status int, code string) *http.Response {
	r.t.Helper()
	res, got := r.chat(body)
	var f faultBody
	if err := json.Unmarshal([]byte(got), &f); err != nil || res.StatusCode != status || f.Error.Code != code {
		r.t.Errorf("the chat answered %d %s, want %d %s", res.StatusCode, got, status, code)
	}
	if strings.Contains(got, teamKey) {
		r.t.Error("a refusal carries the tenant's key")
	}
	return res
}

func (g *fakeGateway) expectNoChat(t *testing.T) {
	t.Helper()
	if n := len(g.sent); n != 0 {
		t.Errorf("%d chats reached the gateway", n)
	}
}

func readSome(t *testing.T, from io.Reader, want string) {
	t.Helper()
	got := make([]byte, len(want))
	if _, err := io.ReadFull(from, got); err != nil || string(got) != want {
		t.Fatalf("read %q (%v), want %q", got, err, want)
	}
}

func TestAChatIsSentAsTheTenantAndCarriesNothingElseOfTheBrowser(t *testing.T) {
	r, g, _ := newChatRig(t)
	if s := r.session(); !s.Chat {
		t.Errorf("the session is %+v, want the playground offered", s)
	}
	if _, body := r.do(http.MethodGet, modelsPath, nil); strings.TrimSpace(body) != `{"tenant":"team-a","models":["small"]}` {
		t.Errorf("the models are %s", body)
	}
	res := r.open(t.Context(), aChat, map[string]string{"Authorization": "Bearer of-the-browser", requestIDHeader: "chosen-by-the-browser"})
	body, err := io.ReadAll(res.Body)
	if err != nil || string(body) != aPiece+theEnd {
		t.Errorf("the reply is %q (%v)", body, err)
	}
	got := <-g.sent
	id := got.header.Get(requestIDHeader)
	if !strings.HasPrefix(id, "console-") || len(id) < 30 || res.Header.Get(requestIDHeader) != id {
		t.Errorf("the gateway got the request id %q and the page %q", id, res.Header.Get(requestIDHeader))
	}
	if c := got.header.Get("Cookie") + got.header.Get(csrfHeader); c != "" {
		t.Errorf("the gateway got the browser's %q", c)
	}
	if len(got.body) != 4 || got.body["model"] != "small" || got.body["stream"] != true || got.body["max_tokens"] != float64(maxReplyTokens) {
		t.Errorf("the gateway got %v", got.body)
	}
	for k, v := range res.Header {
		if strings.Contains(strings.Join(v, ""), teamKey) {
			t.Errorf("the answer's %s carries the tenant's key", k)
		}
	}
}

func TestOnlyWhoMaySpendTheTenantsBudgetMayChat(t *testing.T) {
	for name, tc := range map[string]struct {
		as   string
		view bool
	}{
		"a viewer": {tenantUser, true}, "an administrator, who has no tenant": {adminUser, false}, "an unmapped account": {stranger, false},
	} {
		r, g, _ := newChatRig(t)
		r.newBrowser()
		r.api.viewer = tc.view
		r.signIn(tc.as)
		if r.session().Chat {
			t.Errorf("%s is offered the playground", name)
		}
		r.expectFault(aChat, http.StatusForbidden, "chat_not_permitted")
		if got := r.status(modelsPath); got != http.StatusForbidden {
			t.Errorf("the models answered %d to %s", got, name)
		}
		g.expectNoChat(t)
	}
}

func TestAnAccountThatLosesTheRightLosesItWithTheNextChat(t *testing.T) {
	r, g, _ := newChatRig(t)
	r.api.viewer = true
	r.expectFault(aChat, http.StatusForbidden, "chat_not_permitted")
	r.api.me = http.StatusUnauthorized
	if res, _ := r.chat(aChat); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a chat with a token the control API refuses answered %d", res.StatusCode)
	}
	g.expectNoChat(t)
}

func TestAChatOfAnotherSessionsPageIsRefused(t *testing.T) {
	r, g, _ := newChatRig(t)
	r.page = "of-another-session"
	r.expectFault(aChat, http.StatusForbidden, "session_ended")
	g.expectNoChat(t)
}

func TestAConversationIsNotSentAsAnotherTenantThanItWasHeldUnder(t *testing.T) {
	r, g, _ := newChatRig(t)
	r.expectFault(strings.Replace(aChat, "team-a", "team-b", 1), http.StatusConflict, "tenant_changed")
	g.expectNoChat(t)
}

func TestTheModelIsCheckedOnEveryChat(t *testing.T) {
	r, g, _ := newChatRig(t)
	r.expectFault(strings.Replace(aChat, "small", "of-another-tenant", 1), http.StatusNotFound, "model_not_found")
	g.expectNoChat(t)
}

func TestAKeyFiledUnderTheWrongTenantIsNotUsed(t *testing.T) {
	r, g, _ := newChatRig(t)
	g.owner = "team-b"
	r.expectFault(aChat, http.StatusServiceUnavailable, "no_tenant_key")
	g.expectNoChat(t)
}

func TestAKeyIsReadForEveryChat(t *testing.T) {
	r, _, keys := newChatRig(t)
	file := filepath.Join(keys, "team-a")
	if err := os.WriteFile(file, []byte("a-revoked-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Not a 401, which the page would take for the end of its own session.
	r.expectFault(aChat, http.StatusBadGateway, "tenant_key_refused")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	r.expectFault(aChat, http.StatusServiceUnavailable, "no_tenant_key")
}

func TestARefusalOfTheGatewaysKeepsItsCodeAndRetryTime(t *testing.T) {
	r, g, _ := newChatRig(t)
	g.answer = func(_ context.Context, w http.ResponseWriter) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"rate_limited","message":"too many requests"}}`)
	}
	res := r.expectFault(aChat, http.StatusTooManyRequests, "rate_limited")
	if got := res.Header.Get("Retry-After"); got != "7" {
		t.Errorf("Retry-After is %q", got)
	}
	if res.Header.Get(requestIDHeader) == "" {
		t.Error("a refused chat has no request id to ask about")
	}
}

func TestAChatThatIsNoChatIsRefused(t *testing.T) {
	r, g, _ := newChatRig(t)
	for name, body := range map[string]string{
		"no JSON":             `hello`,
		"no tenant":           strings.Replace(aChat, `"tenant":"team-a",`, "", 1),
		"no message":          `{"tenant":"team-a","model":"small","messages":[]}`,
		"a blank message":     `{"tenant":"team-a","model":"small","messages":[{"role":"user","content":" "}]}`,
		"a system message":    `{"tenant":"team-a","model":"small","messages":[{"role":"system","content":"x"},{"role":"user","content":"x"}]}`,
		"the model's turn":    `{"tenant":"team-a","model":"small","messages":[{"role":"assistant","content":"x"}]}`,
		"a field of its own":  `{"tenant":"team-a","model":"small","max_tokens":100000,"messages":[{"role":"user","content":"x"}]}`,
		"a second one behind": aChat + aChat,
	} {
		t.Log(name)
		r.expectFault(body, http.StatusBadRequest, "bad_request")
	}
	long := strings.Replace(aChat, "hello", strings.Repeat("x", maxChatBody), 1)
	r.expectFault(long, http.StatusRequestEntityTooLarge, "payload_too_large")
	g.expectNoChat(t)
}

// holdOpen answers one piece and then waits until the console hangs up, which it reports.
func (g *fakeGateway) holdOpen() (hungUp chan struct{}) {
	hungUp = make(chan struct{}, 16)
	g.answer = func(ctx context.Context, w http.ResponseWriter) {
		stream(w, aPiece)
		<-ctx.Done()
		hungUp <- struct{}{}
	}
	return hungUp
}

func within(t *testing.T, what string, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(waitAtMost):
		t.Fatalf("%s did not happen", what)
	}
}

func TestStoppingAReplyEndsItAtTheGateway(t *testing.T) {
	r, g, _ := newChatRig(t)
	hungUp := g.holdOpen()
	ctx, stop := context.WithCancel(t.Context())
	readSome(t, r.open(ctx, aChat, nil).Body, aPiece)
	stop()
	within(t, "the end of the request at the gateway", hungUp)
}

func TestSigningOutEndsARunningReply(t *testing.T) {
	r, g, _ := newChatRig(t)
	hungUp := g.holdOpen()
	res := r.open(t.Context(), aChat, nil)
	readSome(t, res.Body, aPiece)
	if out, _ := r.do(http.MethodPost, "/auth/logout", nil); out.StatusCode != http.StatusNoContent {
		t.Fatalf("signing out answered %d", out.StatusCode)
	}
	within(t, "the end of the request at the gateway", hungUp)
	rest, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(rest), `"code":"session_ended"`) || strings.Contains(string(rest), "[DONE]") {
		t.Errorf("the reply ended with %q", rest)
	}
}

func TestAReplyDoesNotOutliveItsSession(t *testing.T) {
	r, g, _ := newChatRig(t)
	hungUp := g.holdOpen()
	r.clock = time.Hour - 2*time.Second
	res := r.open(t.Context(), aChat, nil)
	within(t, "the end of the request at the gateway", hungUp)
	if rest, _ := io.ReadAll(res.Body); !strings.Contains(string(rest), `"code":"session_ended"`) {
		t.Errorf("the reply ended with %q", rest)
	}
}

func TestABrokenReplyNeverEndsAsAWholeOne(t *testing.T) {
	for name, tc := range map[string]struct {
		pieces []string
		want   string
	}{
		"between events": {[]string{aPiece}, aPiece + `data: {"error":{"code":"gateway_lost","message":"the connection to the gateway broke before the reply was complete"}}` + "\n\n"},
		// Anything written after half an event would complete it.
		"inside an event": {[]string{aPiece, "data: {\"choi"}, aPiece + "data: {\"choi"},
	} {
		r, g, _ := newChatRig(t)
		g.answer = func(_ context.Context, w http.ResponseWriter) {
			stream(w, tc.pieces...)
			panic(http.ErrAbortHandler)
		}
		got, err := io.ReadAll(r.open(t.Context(), aChat, nil).Body)
		if err == nil || string(got) != tc.want {
			t.Errorf("%s: read %q and %v, want %q and an error", name, got, err, tc.want)
		}
	}
}

func TestAnAccountHoldsOnlySoManyReplies(t *testing.T) {
	r, g, _ := newChatRig(t)
	hungUp := g.holdOpen()
	ctx, stop := context.WithCancel(t.Context())
	for range maxChatsPerSubject {
		readSome(t, r.open(ctx, aChat, nil).Body, aPiece)
	}
	r.expectFault(aChat, http.StatusTooManyRequests, "too_many_chats")
	stop()
	for range maxChatsPerSubject {
		within(t, "the end of a reply", hungUp)
	}
	g.answer = func(_ context.Context, w http.ResponseWriter) { stream(w, theEnd) }
	for deadline := time.Now().Add(waitAtMost); ; time.Sleep(10 * time.Millisecond) {
		res, _ := r.chat(aChat)
		if res.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ended replies did not give their places back")
		}
	}
}

func TestThePlaygroundIsOffWithoutAGateway(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(tenantUser)
	if r.session().Chat {
		t.Error("the playground is offered")
	}
	r.expectFault(aChat, http.StatusServiceUnavailable, "playground_off")
}

func TestARequestsUsageIsReadForTheOwnTenantOnly(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(tenantUser)
	if res, body := r.do(http.MethodGet, ownUsage+"/requests?requestId=r1", nil); res.StatusCode != http.StatusOK || !strings.Contains(body, `"r1"`) {
		t.Errorf("the own tenant's request answered %d %s", res.StatusCode, body)
	}
	if got := r.status(otherUsage + "/requests?requestId=r1"); got != http.StatusForbidden {
		t.Errorf("another tenant's request answered %d", got)
	}
}
