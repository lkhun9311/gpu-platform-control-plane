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
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	requestIDHeader = "X-Request-Id"

	// These are settings, not measurements.
	// maxChat bounds one reply, and with it how long a removed mapping can still be answered.
	maxChat = 5 * time.Minute
	// maxChatBody holds a long conversation of plain text and is below the gateway's own cap of 1 MiB.
	maxChatBody = 256 << 10
	// maxReplyTokens bounds what one click can cost the tenant.
	maxReplyTokens = 1024
	// maxChatsPerSubject keeps one account from holding this server's connections.
	maxChatsPerSubject = 4
	// faultWriteTimeout is what a reader that stopped reading gets on top of maxChat.
	faultWriteTimeout = 5 * time.Second
)

var (
	errSessionEnded = errors.New("the session ended")
	errChatTooLong  = errors.New("the reply took longer than the console allows")
	wholeSeconds    = regexp.MustCompile(`^[0-9]{1,5}$`)
)

// fault is a refusal in the shape the gateway uses, so the page reads one shape whichever server refused.
type fault struct {
	status     int
	code       string
	message    string
	retryAfter string
}

type faultBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (f *fault) body() []byte {
	var b faultBody
	b.Error.Code, b.Error.Message = f.code, f.message
	raw, _ := json.Marshal(b)
	return raw
}

func (f *fault) write(w http.ResponseWriter) {
	if f.retryAfter != "" {
		w.Header().Set("Retry-After", f.retryAfter)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(f.status)
	_, _ = w.Write(f.body())
}

// payer is the tenant a chat is charged to, with the key this server calls the gateway with.
// The key is never written to an answer, a log line or a cookie.
type payer struct {
	tenant string
	key    string
}

// payerOf answers the request itself and returns false unless the signed-in person may chat as its tenant now.
// The tenant is the control API's answer to this very request, so nothing the browser sent can choose it.
func (s *Server) payerOf(w http.ResponseWriter, r *http.Request) (session, payer, bool) {
	sess, who, ok := s.identified(w, r)
	if !ok {
		return session{}, payer{}, false
	}
	refuse := func(f *fault) (session, payer, bool) {
		f.write(w)
		return session{}, payer{}, false
	}
	switch {
	case s.cfg.GatewayURL == "":
		return refuse(&fault{status: http.StatusServiceUnavailable, code: "playground_off", message: "no gateway is configured for the playground"})
	case !who.Chat || !tenantName.MatchString(who.Tenant):
		return refuse(&fault{status: http.StatusForbidden, code: "chat_not_permitted", message: "this account may not chat at its tenant's cost"})
	}
	// Read for every request, so a rotated or removed key counts from the next one on.
	// The name passed tenantName, so it cannot lead out of the directory.
	key, err := ReadSecret(filepath.Join(s.cfg.GatewayKeysDir, who.Tenant))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Error("a tenant's gateway key could not be read", "tenant", who.Tenant, "error", err)
		}
		return refuse(&fault{status: http.StatusServiceUnavailable, code: "no_tenant_key", message: "the console holds no gateway key for this tenant"})
	}
	return sess, payer{tenant: who.Tenant, key: key}, true
}

// listModels answers the models the signed-in person's tenant can call.
func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	_, p, ok := s.payerOf(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), upstreamTimeout)
	defer cancel()
	models, f := s.modelsOf(ctx, p)
	if f != nil {
		f.write(w)
		return
	}
	writeJSON(w, struct {
		Tenant string   `json:"tenant"`
		Models []string `json:"models"`
	}{p.tenant, models})
}

func (s *Server) gatewayRequest(ctx context.Context, method, path string, p payer, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(s.cfg.GatewayURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.key)
	return req, nil
}

// modelsOf asks the gateway what the key can call, and requires that the key is the tenant's.
// A key filed under another tenant's name would otherwise answer one tenant's people and charge another.
func (s *Server) modelsOf(ctx context.Context, p payer) ([]string, *fault) {
	unreachable := &fault{status: http.StatusBadGateway, code: "gateway_unreachable", message: "the gateway could not be reached"}
	req, err := s.gatewayRequest(ctx, http.MethodGet, "/v1/models", p, nil)
	if err != nil {
		return nil, unreachable
	}
	res, err := s.gateway.Do(req)
	if err != nil {
		slog.Error("the gateway did not list a tenant's models", "tenant", p.tenant, "error", err)
		return nil, unreachable
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, gatewayFault(res, p)
	}
	var list struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&list); err != nil {
		slog.Error("the gateway's model list could not be read", "tenant", p.tenant, "error", err)
		return nil, unreachable
	}
	models := []string{}
	for _, m := range list.Data {
		if m.OwnedBy != p.tenant {
			slog.Error("the key filed for a tenant belongs to another one", "tenant", p.tenant, "owner", m.OwnedBy)
			return nil, &fault{status: http.StatusServiceUnavailable, code: "no_tenant_key", message: "the console holds no gateway key for this tenant"}
		}
		models = append(models, m.ID)
	}
	return models, nil
}

// gatewayFault passes on what the gateway said about a refused request.
//
// Its 401 is about this server's key and becomes a 502, because the page takes a 401 for the end of its own session.
func gatewayFault(res *http.Response, p payer) *fault {
	var b faultBody
	_ = json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&b)
	f := &fault{status: res.StatusCode, code: b.Error.Code, message: b.Error.Message}
	if after := res.Header.Get("Retry-After"); wholeSeconds.MatchString(after) {
		f.retryAfter = after
	}
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		slog.Error("the gateway refused the key filed for a tenant", "tenant", p.tenant)
		return &fault{status: http.StatusBadGateway, code: "tenant_key_refused", message: "the gateway does not accept the key the console holds for this tenant"}
	case res.StatusCode < 400:
		return &fault{status: http.StatusBadGateway, code: "gateway_unreachable", message: "the gateway answered something the console does not know"}
	case f.code == "":
		f.code, f.message = "gateway_error", http.StatusText(res.StatusCode)
	}
	return f
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chatRequest is all a browser may choose.
//
// Tenant chooses nothing: it is the tenant the page showed the conversation under, and a chat whose tenant is another one by now is refused.
type chatRequest struct {
	Tenant   string        `json:"tenant"`
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

// readChat reads the whole body, which is also what lets net/http notice a browser that hangs up later.
func readChat(w http.ResponseWriter, r *http.Request) (chatRequest, *fault) {
	var c chatRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxChatBody))
	// A field this server drops in silence would read as one it honoured.
	dec.DisallowUnknownFields()
	err := dec.Decode(&c)
	if err == nil {
		if _, end := dec.Token(); end != io.EOF {
			err = errors.New("something follows the request")
		}
	}
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return c, &fault{status: http.StatusRequestEntityTooLarge, code: "payload_too_large", message: "the conversation is too long; start a new one"}
	}
	valid := err == nil && c.Tenant != "" && c.Model != "" && len(c.Messages) > 0 && c.Messages[len(c.Messages)-1].Role == "user"
	for _, m := range c.Messages {
		valid = valid && (m.Role == "user" || m.Role == "assistant") && strings.TrimSpace(m.Content) != ""
	}
	if !valid {
		return c, &fault{status: http.StatusBadRequest, code: "bad_request", message: "a chat needs its tenant, a model and messages that end with the person's"}
	}
	return c, nil
}

// chat sends one conversation to the gateway as the signed-in person's tenant and passes the reply on as it comes.
//
// The request to the gateway hangs on the browser's: whoever stops reading, by the stop button or by leaving, ends it there too.
func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	sess, p, ok := s.payerOf(w, r)
	if !ok {
		return
	}
	in, f := readChat(w, r)
	if f != nil {
		f.write(w)
		return
	}
	// An account can move to another tenant while its page stays open, and the conversation belongs to the one it was held under.
	if in.Tenant != p.tenant {
		(&fault{status: http.StatusConflict, code: "tenant_changed", message: "this account belongs to another tenant now; the conversation was not sent"}).write(w)
		return
	}
	if !s.sessions.startChat(sess.subject) {
		(&fault{status: http.StatusTooManyRequests, code: "too_many_chats", message: "this account has as many replies running as it may", retryAfter: "5"}).write(w)
		return
	}
	defer s.sessions.endChat(sess.subject)

	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	limit, why := maxChat, errChatTooLong
	if left := sess.expires.Sub(s.now()); left < limit {
		limit, why = left, errSessionEnded
	}
	defer time.AfterFunc(limit, func() { cancel(why) }).Stop()
	defer context.AfterFunc(sess.life, func() { cancel(errSessionEnded) })()
	// A browser that stops reading without closing would otherwise hold this handler in a write that no context ends.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(limit + faultWriteTimeout))
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()

	models, f := s.modelsOf(ctx, p)
	if f == nil && !slices.Contains(models, in.Model) {
		f = &fault{status: http.StatusNotFound, code: "model_not_found", message: "this tenant has no such model"}
	}
	if f != nil {
		orCause(ctx, f).write(w)
		return
	}
	body, err := json.Marshal(map[string]any{
		"model": in.Model, "messages": in.Messages, "stream": true, "max_tokens": maxReplyTokens,
	})
	if err != nil {
		http.Error(w, "the chat could not be sent", http.StatusInternalServerError)
		return
	}
	req, err := s.gatewayRequest(ctx, http.MethodPost, "/v1/chat/completions", p, body)
	if err != nil {
		http.Error(w, "the chat could not be sent", http.StatusInternalServerError)
		return
	}
	// Made here and never taken from the browser, so that no two chats share a usage record's id.
	id := "console-" + rand.Text()
	req.Header.Set(requestIDHeader, id)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	w.Header().Set(requestIDHeader, id)
	res, err := s.gateway.Do(req)
	if err != nil {
		slog.Error("a chat did not reach the gateway", "tenant", p.tenant, "request_id", id, "error", err)
		orCause(ctx, &fault{status: http.StatusBadGateway, code: "gateway_unreachable", message: "the gateway could not be reached"}).write(w)
		return
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		gatewayFault(res, p).write(w)
		return
	}
	if t, _, err := mime.ParseMediaType(res.Header.Get("Content-Type")); err != nil || t != "text/event-stream" {
		(&fault{status: http.StatusBadGateway, code: "not_a_stream", message: "the model server did not answer with a stream"}).write(w)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	// Tells a proxy in front, such as nginx, not to hold the reply back until it is whole.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	relayStream(ctx, w, rc, bufio.NewReader(res.Body))
}

// orCause names why this server itself ended the request, when it did, and otherwise returns f.
func orCause(ctx context.Context, f *fault) *fault {
	switch {
	case errors.Is(context.Cause(ctx), errSessionEnded):
		return &fault{status: http.StatusUnauthorized, code: "session_ended", message: "the session ended before the reply was complete"}
	case errors.Is(context.Cause(ctx), errChatTooLong):
		return &fault{status: http.StatusGatewayTimeout, code: "reply_too_long", message: "the reply took longer than the console allows"}
	}
	return f
}

// relayStream passes the event stream on and never lets a broken one end as a whole one.
//
// The gateway ends a stream it can no longer finish with an error event, which passes through like any other.
// When this server's own reading breaks it writes such an event itself, on an event boundary only, because after half an event it would complete that one.
// Either way the connection is aborted, so a page that reads neither still sees no clean end.
// The reader is a concrete type, so code analysis follows the gateway's reply and not every Read of the program; it still hands on each piece as it comes.
func relayStream(ctx context.Context, w http.ResponseWriter, rc *http.ResponseController, from *bufio.Reader) {
	buf := make([]byte, 8<<10)
	tail := []byte("\n\n")
	for {
		n, err := from.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
			tail = append(tail, buf[max(0, n-4):n]...)
			tail = slices.Clone(tail[max(0, len(tail)-4):])
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			if bytes.HasSuffix(tail, []byte("\n\n")) || bytes.HasSuffix(tail, []byte("\r\n\r\n")) {
				f := orCause(ctx, &fault{code: "gateway_lost", message: "the connection to the gateway broke before the reply was complete"})
				_, _ = w.Write([]byte("data: " + string(f.body()) + "\n\n"))
				_ = rc.Flush()
			}
			panic(http.ErrAbortHandler)
		}
	}
}
