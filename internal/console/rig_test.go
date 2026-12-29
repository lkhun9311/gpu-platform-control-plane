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
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

const (
	testClientID = "console-client"
	testSecret   = "made-for-this-test"

	tenantUser = "100000000000000000001"
	adminUser  = "100000000000000000002"
	stranger   = "100000000000000000009"

	gatewayRoute = "/gateway/usage"
)

// claims are an ID token's, for a test to spoil one of.
type claims map[string]any

// fakeIssuer signs people in with a key made for this run.
// It lets a code be used twice, as Google does not, so that a refused replay is the console's own doing.
type fakeIssuer struct {
	*httptest.Server
	key *rsa.PrivateKey
	// subject is who signs in, and spoil changes what the next token says or how it is signed.
	subject   string
	spoil     func(claims)
	header    map[string]any
	alter     func(token string) string
	challenge string
	nonce     string
	exchanges atomic.Int32
	// elsewhere, when set, is where the token endpoint redirects to.
	elsewhere string
	// hold, when set, keeps every exchange open until it is closed, and arrived says that one is waiting.
	hold    chan struct{}
	arrived chan struct{}
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIssuer{key: key, subject: tenantUser, header: map[string]any{"alg": "RS256", "kid": "k1"}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"keys": []map[string]string{{
			"kid": "k1", "kty": "RSA",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		f.exchanges.Add(1)
		if f.hold != nil {
			f.arrived <- struct{}{}
			<-f.hold
		}
		if f.elsewhere != "" {
			http.Redirect(w, r, f.elsewhere, http.StatusTemporaryRedirect)
			return
		}
		verifier := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if r.PostFormValue("client_secret") != testSecret ||
			base64.RawURLEncoding.EncodeToString(verifier[:]) != f.challenge {
			http.Error(w, "invalid_grant", http.StatusBadRequest)
			return
		}
		c := claims{
			"iss": f.URL, "aud": testClientID, "sub": f.subject, "nonce": f.nonce, "email": "pat@example.com",
			"exp": time.Now().Add(time.Hour).Unix(),
		}
		if f.spoil != nil {
			f.spoil(c)
		}
		token := f.sign(t, c)
		if f.alter != nil {
			token = f.alter(token)
		}
		writeJSON(w, map[string]string{"id_token": token, "access_token": "not-used"})
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeIssuer) sign(t *testing.T, c claims) string {
	t.Helper()
	part := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	signed := part(f.header) + "." + part(c)
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// fakeControlAPI answers as the control API does, by the subject of the token it gets.
// The real one verifies the token as well; PersonSignInTest in services/control-api covers that side.
type fakeControlAPI struct {
	*httptest.Server
	// me overrides the status of the identity answer.
	me int
	// viewer makes the tenant's user one who may not chat.
	viewer bool
	// clusterDown makes it answer as when it cannot reach the cluster.
	clusterDown bool
	// as, when set, is the identity answer of the tenant's user, for a test of another role.
	as map[string]any
	// ledger answers a request's usage, and audit answers a page of the log.
	ledger string
	audit  func(q url.Values) any
	seen   []*http.Request
}

func newFakeControlAPI(t *testing.T) *fakeControlAPI {
	t.Helper()
	f := &fakeControlAPI{}
	subject := func(r *http.Request) string {
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		var c struct {
			Sub string `json:"sub"`
		}
		if len(parts) == 3 {
			_ = decodePart(parts[1], &c)
		}
		return c.Sub
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/me", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case f.me != 0:
			w.WriteHeader(f.me)
		case subject(r) == adminUser:
			writeJSON(w, map[string]any{"admin": true, "tenant": nil})
		case subject(r) == tenantUser && f.as != nil:
			writeJSON(w, f.as)
		case subject(r) == tenantUser:
			writeJSON(w, map[string]any{"admin": false, "tenant": "team-a", "chat": !f.viewer})
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	})
	mux.HandleFunc("GET /api/v1/tenants/{tenant}/usage", func(w http.ResponseWriter, r *http.Request) {
		tenant := r.PathValue("tenant")
		if subject(r) != adminUser && (subject(r) != tenantUser || tenant != "team-a") {
			http.Error(w, "not permitted for this caller", http.StatusForbidden)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "planted", Value: "x"})
		writeJSON(w, map[string]any{"tenant": tenant})
	})
	mux.HandleFunc("GET /api/v1/tenants/{tenant}/usage/requests", func(w http.ResponseWriter, r *http.Request) {
		if subject(r) != tenantUser || r.PathValue("tenant") != "team-a" {
			http.Error(w, "not permitted for this caller", http.StatusForbidden)
			return
		}
		writeJSON(w, map[string]any{"requestId": r.URL.Query().Get("requestId")})
	})
	for _, what := range []string{"deployments", "audit"} {
		mux.HandleFunc("GET /api/v1/tenants/{tenant}/"+what, func(w http.ResponseWriter, r *http.Request) {
			if subject(r) != adminUser && (subject(r) != tenantUser || r.PathValue("tenant") != "team-a") {
				http.Error(w, "not permitted for this caller", http.StatusForbidden)
				return
			}
			if f.clusterDown && what == "deployments" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"status":503,"code":"cluster_unreachable"}`))
				return
			}
			writeJSON(w, map[string]any{"what": what, "tenant": r.PathValue("tenant"), "before": r.URL.Query().Get("before")})
		})
	}
	mux.HandleFunc("GET /api/v1/audit/recent", func(w http.ResponseWriter, r *http.Request) {
		if subject(r) != adminUser {
			http.Error(w, "not permitted for this caller", http.StatusForbidden)
			return
		}
		if f.audit != nil {
			writeJSON(w, f.audit(r.URL.Query()))
			return
		}
		writeJSON(w, map[string]any{"entries": []any{}})
	})
	mux.HandleFunc("GET /api/v1/usage/requests", func(w http.ResponseWriter, r *http.Request) {
		if subject(r) != adminUser || f.ledger == "" {
			http.Error(w, "not permitted for this caller", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, f.ledger)
	})
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.seen = append(f.seen, r.Clone(r.Context()))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

// rig is the console with a fake issuer, a fake control API and a source that would answer anyone.
type rig struct {
	t      *testing.T
	issuer *fakeIssuer
	api    *fakeControlAPI
	url    string
	client *http.Client
	clock  time.Duration
	// page is the token the open page got with its session, which it sends with every read.
	page    string
	server  *Server
	sourced int
}

func newRig(t *testing.T, change func(*Config)) *rig {
	t.Helper()
	r := &rig{t: t, issuer: newFakeIssuer(t), api: newFakeControlAPI(t)}
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.sourced++
		writeJSON(w, map[string]any{"items": []any{"every tenant's"}})
	}))
	t.Cleanup(source.Close)
	var handler http.Handler
	// TLS, because a cookie jar keeps to the Secure attribute as a browser does.
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { handler.ServeHTTP(w, req) }))
	t.Cleanup(front.Close)
	cfg := Config{
		SignIn: true, ClientID: testClientID, ClientSecret: testSecret, PublicURL: front.URL,
		Provider: Provider{
			Issuer: r.issuer.URL, AuthURL: r.issuer.URL + "/auth", TokenURL: r.issuer.URL + "/token", KeysURL: r.issuer.URL + "/keys",
		},
		ControlAPIURL: r.api.URL, KubernetesURL: source.URL, PrometheusURL: source.URL,
		Files: http.FS(fstest.MapFS{"index.html": {Data: []byte("the page")}}),
		Now:   func() time.Time { return time.Now().Add(r.clock) },
	}
	if change != nil {
		change(&cfg)
	}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	handler, r.server = s.Handler(), s
	r.url, r.client = front.URL, front.Client()
	r.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r.newBrowser()
	return r
}

func (r *rig) newBrowser() {
	r.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		r.t.Fatal(err)
	}
	r.client.Jar = jar
}

func (r *rig) do(method, path string, header map[string]string) (*http.Response, string) {
	r.t.Helper()
	req, err := http.NewRequest(method, r.url+path, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	if r.page != "" {
		req.Header.Set(csrfHeader, r.page)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := r.client.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return res, string(body)
}

func (r *rig) status(path string) int {
	r.t.Helper()
	res, _ := r.do(http.MethodGet, path, nil)
	return res.StatusCode
}

// leave starts a sign-in and returns the path the issuer would send the browser back to.
func (r *rig) leave() string {
	r.t.Helper()
	res, _ := r.do(http.MethodGet, "/auth/login", nil)
	if res.StatusCode != http.StatusSeeOther {
		r.t.Fatalf("login answered %d", res.StatusCode)
	}
	to, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		r.t.Fatal(err)
	}
	q := to.Query()
	r.issuer.challenge, r.issuer.nonce = q.Get("code_challenge"), q.Get("nonce")
	if q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != r.url+callbackPath || q.Get("nonce") == "" {
		r.t.Fatalf("the sign-in request is %v", q)
	}
	return callbackPath + "?code=c1&state=" + url.QueryEscape(q.Get("state"))
}

// cookies are what the browser holds, for a test to carry to another one.
func (r *rig) cookies() []*http.Cookie {
	r.t.Helper()
	return r.client.Jar.Cookies(r.origin())
}

func (r *rig) origin() *url.URL {
	r.t.Helper()
	at, err := url.Parse(r.url)
	if err != nil {
		r.t.Fatal(err)
	}
	return at
}

func (r *rig) signIn(subject string) {
	r.t.Helper()
	r.issuer.subject = subject
	if got := r.status(r.leave()); got != http.StatusSeeOther {
		r.t.Fatalf("the callback answered %d, want a redirect to the page", got)
	}
	r.page = r.session().CSRFToken
}

func (r *rig) session() sessionAnswer {
	r.t.Helper()
	res, body := r.do(http.MethodGet, "/auth/session", nil)
	var a sessionAnswer
	if err := json.Unmarshal([]byte(body), &a); err != nil || res.StatusCode != http.StatusOK {
		r.t.Fatalf("the session answered %d %s", res.StatusCode, body)
	}
	return a
}

// expectRefusedSignIn requires that the callback starts no session.
func (r *rig) expectRefusedSignIn(path string) {
	r.t.Helper()
	res, _ := r.do(http.MethodGet, path, nil)
	if res.StatusCode < 400 {
		r.t.Errorf("the callback answered %d, want a refusal", res.StatusCode)
	}
	if got := r.session().State; got != stateSignedOut {
		r.t.Errorf("the state after a refused sign-in is %q", got)
	}
}
