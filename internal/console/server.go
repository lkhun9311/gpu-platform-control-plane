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

// Package console serves the operations console to signed-in people.
//
// It ends the OpenID Connect authorization code flow, keeps each person's ID token on the server, and calls the control API with it.
// It decides nothing about tenants: the control API maps the token's subject to a role and a tenant and answers for itself.
package console

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

const (
	callbackPath = "/auth/callback"
	csrfHeader   = "X-CSRF-Token"

	// upstreamTimeout bounds each call this server makes; a setting, not a measurement.
	upstreamTimeout = 15 * time.Second

	// maxExchanges is how many codes may be at the issuer at once; a setting, not a measurement.
	// Anyone can start a sign-in and come back with a made-up code, and each costs a call to the issuer.
	maxExchanges = 8

	inferenceDeploymentsPath = "/apis/platform.lkhun9311.github.io/v1/inferencedeployments"
	prometheusQueryPath      = "/api/v1/query"
	// What Prometheus says of itself in the status of an answer that holds a result.
	prometheusSuccess = "success"
)

// tenantName is the control API's own rule for a tenant's name, so nothing else can reach its path.
var tenantName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Config says who may sign in and where the data comes from.
type Config struct {
	// SignIn false serves the page and refuses every request for data, until an operator has a client to configure.
	SignIn       bool
	Provider     Provider
	ClientID     string
	ClientSecret string
	// PublicURL is the origin people open the console at, which the issuer sends them back to.
	PublicURL     string
	ControlAPIURL string
	// ControlAPIPlaintext accepts http to a control API that is not on this machine.
	ControlAPIPlaintext bool
	// KubernetesURL and PrometheusURL are read for platform administrators only, except for a tenant's own request rate; empty leaves the screen without a source.
	KubernetesURL string
	PrometheusURL string
	// GatewayURL is where the playground's chats go; empty leaves the playground out.
	GatewayURL string
	// GatewayPlaintext accepts http to a gateway that is not on this machine.
	GatewayPlaintext bool
	// GatewayKeysDir holds one file per tenant, named after it, with an API key of that tenant's.
	GatewayKeysDir string
	// Evidence is the log store, the trace store and billing, for the administrators' alarm, log and request screens.
	// Its Usage is not read: the ledger is the control API's, which is asked as the person.
	Evidence incident.Sources
	// EvidencePlaintext accepts http to a log store and a billing service that are not on this machine.
	EvidencePlaintext bool
	// Files is the built page.
	Files http.FileSystem
	// IssuerClient and ControlAPIClient are apart so that a private CA trusted for the control API is not trusted for the issuer.
	// Nil uses a default one.
	IssuerClient     *http.Client
	ControlAPIClient *http.Client
	Now              func() time.Time
}

// Validate refuses a configuration that would sign nobody in, or would send a token where others can read it.
func (c Config) Validate() error {
	if !c.SignIn {
		return nil
	}
	if c.ClientID == "" || c.ClientSecret == "" {
		return errors.New("sign-in needs a client ID and a client secret")
	}
	public, err := url.Parse(c.PublicURL)
	if err != nil || public.Host == "" || strings.TrimSuffix(c.PublicURL, "/") != public.Scheme+"://"+public.Host {
		return errors.New("the public URL must be an origin such as https://console.example.com")
	}
	if !carriesSecrets(public, false) {
		return errors.New("the public URL must be https, except on this machine: the session cookie is sent over https only")
	}
	api, err := url.Parse(c.ControlAPIURL)
	if err != nil || api.Host == "" {
		return errors.New("sign-in needs the control API's URL")
	}
	if !carriesSecrets(api, c.ControlAPIPlaintext) {
		return errors.New("the control API's URL must be https, because each request carries a person's token; plaintext has a setting of its own")
	}
	if err := c.validateEvidence(); err != nil {
		return err
	}
	if c.GatewayURL == "" {
		return nil
	}
	gateway, err := url.Parse(c.GatewayURL)
	if err != nil || gateway.Host == "" {
		return errors.New("the gateway's URL is not one")
	}
	if !carriesSecrets(gateway, c.GatewayPlaintext) {
		return errors.New("the gateway's URL must be https, because each request carries a tenant's key; plaintext has a setting of its own")
	}
	if c.GatewayKeysDir == "" {
		return errors.New("the playground needs a directory of tenants' gateway keys")
	}
	return nil
}

// carriesSecrets says whether a credential may travel to u: over https, or over http on this machine or where the operator accepted it.
func carriesSecrets(u *url.URL, plaintext bool) bool {
	return u.Scheme == "https" || onTheWeb(u) && (plaintext || loopback(u))
}

func onTheWeb(u *url.URL) bool { return u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") }

func loopback(u *url.URL) bool {
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
}

// Server is the console's backend.
type Server struct {
	cfg      Config
	now      func() time.Time
	sessions *sessions
	attempts cipher.AEAD
	// exchanges holds one entry per code that is at the issuer.
	exchanges chan struct{}
	issuer    *http.Client
	api       *http.Client
	// source reads Kubernetes and Prometheus and carries no credential of the person's.
	source *http.Client
	// gateway carries a tenant's key and has no timeout of its own, because a reply streams for longer than a read may take.
	gateway *http.Client
	// evidence reads Prometheus and the log store for the operations routes.
	evidence *http.Client
	// investigations and opsReads hold one entry for each read of their kind that runs.
	investigations, opsReads chan struct{}
}

// NewServer checks the configuration and prepares an empty set of sessions.
func NewServer(cfg Config) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.PublicURL = strings.TrimSuffix(cfg.PublicURL, "/")
	// The key lives as long as the process: a restart ends the sessions anyway, and a sign-in under way with them.
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	stream := http.DefaultTransport.(*http.Transport).Clone()
	// A compressed stream could arrive in blocks and not event by event.
	stream.DisableCompression = true
	gateway := credentialClient(&http.Client{Transport: stream})
	gateway.Timeout = 0
	return &Server{
		cfg: cfg, now: cfg.Now, sessions: newSessions(cfg.Now), attempts: aead,
		exchanges: make(chan struct{}, maxExchanges),
		issuer:    credentialClient(cfg.IssuerClient), api: credentialClient(cfg.ControlAPIClient),
		source: &http.Client{Timeout: upstreamTimeout}, gateway: gateway,
		evidence: credentialClient(nil), investigations: make(chan struct{}, maxInvestigations), opsReads: make(chan struct{}, maxOpsReads),
	}, nil
}

// credentialClient never follows a redirect, because what it sends is meant for one address.
func credentialClient(base *http.Client) *http.Client {
	c := http.Client{}
	if base != nil {
		c = *base
	}
	c.Timeout = upstreamTimeout
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

func (s *Server) redirectURI() string { return s.cfg.PublicURL + callbackPath }

// Handler serves the page, the sign-in and the reads the page makes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/session", s.serveSession)
	mux.HandleFunc("GET /auth/login", s.login)
	mux.HandleFunc("GET "+callbackPath, s.callback)
	mux.HandleFunc("POST /auth/logout", s.logout)
	// Each upstream path is written out, so no path a browser sends reaches an upstream as it came.
	mux.HandleFunc("GET /api/v1/tenants/{tenant}/usage", func(w http.ResponseWriter, r *http.Request) {
		tenant := r.PathValue("tenant")
		if !tenantName.MatchString(tenant) {
			http.NotFound(w, r)
			return
		}
		s.readControlAPI(w, r, "/api/v1/tenants/"+tenant+"/usage")
	})
	// How one request was counted, for the link beside a reply.
	mux.HandleFunc("GET /api/v1/tenants/{tenant}/usage/requests", func(w http.ResponseWriter, r *http.Request) {
		tenant := r.PathValue("tenant")
		if !tenantName.MatchString(tenant) {
			http.NotFound(w, r)
			return
		}
		s.readControlAPI(w, r, "/api/v1/tenants/"+tenant+"/usage/requests")
	})
	// What a tenant may see of its deployments and of the audit log is the control API's decision, for this page and for REST alike.
	for _, what := range []string{"deployments", "audit"} {
		mux.HandleFunc("GET /api/v1/tenants/{tenant}/"+what, func(w http.ResponseWriter, r *http.Request) {
			tenant := r.PathValue("tenant")
			if !tenantName.MatchString(tenant) {
				http.NotFound(w, r)
				return
			}
			s.readControlAPI(w, r, "/api/v1/tenants/"+tenant+"/"+what)
		})
	}
	mux.HandleFunc("GET "+auditPath, func(w http.ResponseWriter, r *http.Request) {
		s.readControlAPI(w, r, auditPath)
	})
	for _, routes := range []map[string]http.HandlerFunc{s.opsRoutes(), s.clusterRoutes(), s.recordRoutes()} {
		for path, handler := range routes {
			mux.HandleFunc("GET "+path, handler)
		}
	}
	mux.HandleFunc("GET /api/v1/playground/models", s.listModels)
	mux.HandleFunc("POST /api/v1/playground/chat", s.chat)
	mux.HandleFunc("GET /k8s"+inferenceDeploymentsPath, func(w http.ResponseWriter, r *http.Request) {
		s.readAsAdmin(w, r, s.cfg.KubernetesURL, inferenceDeploymentsPath)
	})
	mux.HandleFunc("GET /prom"+prometheusQueryPath, func(w http.ResponseWriter, r *http.Request) {
		s.readAsAdmin(w, r, s.cfg.PrometheusURL, prometheusQueryPath)
	})
	// A plain file server and no fallback to the page: an unknown path is a 404 and never a 200 that reads like an answer.
	if s.cfg.Files != nil {
		mux.Handle("/", http.FileServer(s.cfg.Files))
	}
	return headers(s.requireCSRF(mux))
}

// headers keeps answers about people out of every cache and the page out of other sites' frames.
func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		// The callback's URL carries the authorization code.
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// requireCSRF refuses every request that could change something unless it carries its session's token.
// It wraps every route instead of being called by each, so a write added later is covered before anyone thinks of it.
func (s *Server) requireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if _, sess, ok := s.session(r); !ok || !fromItsPage(r, sess) {
				(&fault{status: http.StatusForbidden, code: "session_ended", message: "the request does not carry its session's CSRF token"}).write(w)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// fromItsPage reports whether the request carries the token its page got with this session.
func fromItsPage(r *http.Request, sess session) bool {
	return subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeader)), []byte(sess.csrf)) == 1
}

func (s *Server) session(r *http.Request) (string, session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", session{}, false
	}
	sess, ok := s.sessions.get(c.Value)
	return c.Value, sess, ok
}

// The states of the page, as serveSession answers them.
const (
	stateDisabled  = "disabled"
	stateSignedOut = "signedOut"
	stateNoAccess  = "noAccess"
	stateSignedIn  = "signedIn"
)

type sessionAnswer struct {
	State string `json:"state"`
	Admin bool   `json:"admin"`
	// Tenant is empty for an administrator.
	Tenant string `json:"tenant,omitempty"`
	// Chat says whether the page may offer the playground; the server decides again on every chat.
	Chat bool `json:"chat"`
	// Subject is given only to someone without access, who needs it to ask for a mapping.
	Subject   string `json:"subject,omitempty"`
	CSRFToken string `json:"csrfToken,omitempty"`
}

func (s *Server) serveSession(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.SignIn {
		writeJSON(w, sessionAnswer{State: stateDisabled})
		return
	}
	id, sess, ok := s.session(r)
	if !ok {
		writeJSON(w, sessionAnswer{State: stateSignedOut})
		return
	}
	who, err := s.whoIs(r.Context(), sess)
	switch {
	case err == nil && (who.Admin || who.Tenant != ""):
		writeJSON(w, sessionAnswer{State: stateSignedIn, Admin: who.Admin, Tenant: who.Tenant,
			Chat: who.Chat && s.cfg.GatewayURL != "", CSRFToken: sess.csrf})
	case err == nil || refusedWith(err, http.StatusForbidden):
		writeJSON(w, sessionAnswer{State: stateNoAccess, Subject: sess.subject, CSRFToken: sess.csrf})
	case refusedWith(err, http.StatusUnauthorized):
		s.sessions.end(id)
		writeJSON(w, sessionAnswer{State: stateSignedOut})
	default:
		slog.Error("the control API did not say who is signed in", "error", err)
		http.Error(w, "the control API cannot be asked who you are", http.StatusBadGateway)
	}
}

type caller struct {
	Admin  bool   `json:"admin"`
	Tenant string `json:"tenant"`
	// Chat is false when the control API does not say, so an older one opens nothing.
	Chat bool `json:"chat"`
}

// whoIs asks the control API what this person is.
// The answer is never kept, so an account whose mapping is gone loses its access with the next request.
func (s *Server) whoIs(ctx context.Context, sess session) (caller, error) {
	req, err := s.controlAPIRequest(ctx, sess, "/api/v1/me")
	if err != nil {
		return caller{}, err
	}
	var who caller
	return who, getJSON(s.api, req, &who)
}

func refusedWith(err error, status int) bool {
	var se *statusError
	return errors.As(err, &se) && se.status == status
}

// login starts a sign-in.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.SignIn {
		http.Error(w, "sign-in is not configured", http.StatusServiceUnavailable)
		return
	}
	a := attempt{State: rand.Text(), Nonce: rand.Text(), Verifier: rand.Text() + rand.Text(), Expires: s.now().Add(attemptTTL)}
	a.Replaces, _, _ = s.session(r)
	sealed, err := seal(s.attempts, a)
	if err != nil {
		http.Error(w, "the sign-in could not be started", http.StatusInternalServerError)
		return
	}
	// Lax and not Strict, because the browser comes back from the issuer's site and must bring this cookie.
	setCookie(w, attemptCookie, sealed, int(attemptTTL/time.Second), http.SameSiteLaxMode)
	http.Redirect(w, r, s.signInURL(a), http.StatusSeeOther)
}

// callback ends a sign-in: the browser is back from the issuer with a code.
func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.SignIn {
		http.Error(w, "sign-in is not configured", http.StatusServiceUnavailable)
		return
	}
	var a attempt
	started := false
	if c, err := r.Cookie(attemptCookie); err == nil {
		a, started = unseal(s.attempts, c.Value)
	}
	q := r.URL.Query()
	switch {
	case !started || !s.now().Before(a.Expires):
		signInFailed(w, http.StatusBadRequest, "This sign-in was not started in this browser, or it took too long.")
		return
	// The state ties the answer to the browser that asked; without it a link could sign someone in to another's account.
	case subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(a.State)) != 1:
		signInFailed(w, http.StatusBadRequest, "This answer belongs to another sign-in.")
		return
	}
	if q.Get("code") != "" {
		select {
		case s.exchanges <- struct{}{}:
			defer func() { <-s.exchanges }()
		default:
			// The attempt is neither spent nor forgotten, so reloading the page tries again.
			w.Header().Set("Retry-After", "5")
			signInFailed(w, http.StatusServiceUnavailable, "Too many people are signing in. Reload this page in a moment.")
			return
		}
	}
	// Only the sign-in the cookie is for ends it, so a tab left over from an earlier one does not end a newer one.
	setCookie(w, attemptCookie, "", -1, http.SameSiteLaxMode)
	if q.Get("code") == "" {
		signInFailed(w, http.StatusBadRequest, "The sign-in was cancelled.")
		return
	}
	// Spent before the code is tried, so a refused sign-in cannot be tried again either.
	if !s.sessions.spend(a) {
		signInFailed(w, http.StatusBadRequest, "This sign-in was already used.")
		return
	}
	// Not ended by a client that hangs up, because hanging up would otherwise free the slot for another call at once.
	who, err := s.redeem(context.WithoutCancel(r.Context()), q.Get("code"), a)
	if err != nil {
		slog.Warn("a sign-in was refused", "error", err)
		signInFailed(w, http.StatusBadGateway, "The sign-in could not be verified.")
		return
	}
	id, ok := s.sessions.open(who, a.Replaces)
	if !ok {
		slog.Error("a sign-in was turned away because the console holds as many sessions as it may")
		signInFailed(w, http.StatusServiceUnavailable, "The console has no room for another session. Try again later.")
		return
	}
	// Strict, because no other site has a reason to open the console as this person.
	setCookie(w, sessionCookie, id, int(who.expires.Sub(s.now())/time.Second), http.SameSiteStrictMode)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// signInFailed answers a page and not the console, because the browser is on the callback's URL.
// Every message is a constant of this file, so nothing a request carried is written into the page.
func signInFailed(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<!doctype html><html lang=\"en\"><title>Sign-in failed</title><h1>Sign-in failed</h1><p>%s</p><p><a href=\"/\">Back to the console</a></p></html>\n", message)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if id, _, ok := s.session(r); ok {
		s.sessions.end(id)
	}
	setCookie(w, sessionCookie, "", -1, http.SameSiteStrictMode)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) controlAPIRequest(ctx context.Context, sess session, path string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(s.cfg.ControlAPIURL, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+sess.token)
	return req, nil
}

// signedIn answers the request itself and returns false when nobody is signed in.
//
// A read carries its page's token as a write does.
// The cookie is shared by every tab, so after another tab signed in as someone else an open page would otherwise show that account's data under the earlier one's name.
func (s *Server) signedIn(w http.ResponseWriter, r *http.Request) (session, bool) {
	if !s.cfg.SignIn {
		http.Error(w, "sign-in is not configured, so the console serves no data", http.StatusServiceUnavailable)
		return session{}, false
	}
	_, sess, ok := s.session(r)
	if !ok || !fromItsPage(r, sess) {
		http.Error(w, "sign in to read this", http.StatusUnauthorized)
		return session{}, false
	}
	return sess, true
}

// readControlAPI asks the control API as the signed-in person and passes on what it answers, refusals included.
func (s *Server) readControlAPI(w http.ResponseWriter, r *http.Request, path string) {
	sess, ok := s.signedIn(w, r)
	if !ok {
		return
	}
	// The request is built anew, so no header the browser sent, such as an Authorization of its own, goes with it.
	req, err := s.controlAPIRequest(r.Context(), sess, path)
	if err != nil {
		http.Error(w, "the control API could not be asked", http.StatusInternalServerError)
		return
	}
	req.URL.RawQuery = r.URL.RawQuery
	relay(w, s.api, req, "the control API")
}

// identified answers the request itself and returns false unless the control API says now who is signed in.
// Someone it refuses is an empty caller, who may do nothing.
func (s *Server) identified(w http.ResponseWriter, r *http.Request) (session, caller, bool) {
	sess, ok := s.signedIn(w, r)
	if !ok {
		return session{}, caller{}, false
	}
	who, err := s.whoIs(r.Context(), sess)
	switch {
	case refusedWith(err, http.StatusUnauthorized):
		http.Error(w, "sign in again to read this", http.StatusUnauthorized)
		return session{}, caller{}, false
	case refusedWith(err, http.StatusForbidden):
		return sess, caller{}, true
	case err != nil:
		slog.Error("the control API did not say who is signed in", "error", err)
		http.Error(w, "the control API cannot be asked who you are", http.StatusBadGateway)
		return session{}, caller{}, false
	}
	return sess, who, true
}

// readAsAdmin reads a source that knows nothing of tenants, for a platform administrator only.
// Who is one is asked of the control API on every request, because such a source would answer anyone.
func (s *Server) readAsAdmin(w http.ResponseWriter, r *http.Request, base, path string) {
	_, who, ok := s.identified(w, r)
	if !ok {
		return
	}
	if !who.Admin {
		http.Error(w, "this shows every tenant, so only a platform administrator may read it", http.StatusForbidden)
		return
	}
	if base == "" {
		http.Error(w, "no source is configured for this screen", http.StatusServiceUnavailable)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimSuffix(base, "/")+path, nil)
	if err != nil {
		http.Error(w, "the source could not be asked", http.StatusInternalServerError)
		return
	}
	req.Header.Set("Accept", "application/json")
	req.URL.RawQuery = r.URL.RawQuery
	relay(w, s.source, req, "the source")
}

// relay passes on the status and the body and no header but the type, so an upstream cannot set a cookie on this origin.
func relay(w http.ResponseWriter, client *http.Client, req *http.Request, name string) {
	res, err := client.Do(req)
	if err != nil {
		slog.Error("a read failed", "source", name, "error", err)
		http.Error(w, name+" could not be reached", http.StatusBadGateway)
		return
	}
	defer func() { _ = res.Body.Close() }()
	if t := res.Header.Get("Content-Type"); t != "" {
		w.Header().Set("Content-Type", t)
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// ReadSecret reads a client secret from a file, so that it is in neither the process's arguments nor its environment.
func ReadSecret(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(raw))
	if secret == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return secret, nil
}
