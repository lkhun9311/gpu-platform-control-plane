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
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	ownUsage   = "/api/v1/tenants/team-a/usage"
	otherUsage = "/api/v1/tenants/team-b/usage"
)

var adminOnly = []string{"/k8s" + inferenceDeploymentsPath, "/prom" + prometheusQueryPath + "?query=up"}

func TestATenantUserReadsItsTenantAndNoOther(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(tenantUser)
	if got := r.session(); got.State != stateSignedIn || got.Admin || got.Tenant != "team-a" || got.Subject != "" {
		t.Errorf("the session is %+v", got)
	}
	if got := r.status(ownUsage); got != http.StatusOK {
		t.Errorf("its own tenant's usage answered %d", got)
	}
	if res, body := r.do(http.MethodGet, otherUsage, nil); res.StatusCode != http.StatusForbidden {
		t.Errorf("another tenant's usage answered %d %s", res.StatusCode, body)
	}
	for _, path := range adminOnly {
		if got := r.status(path); got != http.StatusForbidden {
			t.Errorf("%s answered %d to a tenant user", path, got)
		}
	}
	if r.sourced != 0 {
		t.Errorf("a source that shows every tenant was read %d times for a tenant user", r.sourced)
	}
}

func TestAnAdministratorReadsEverySource(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(adminUser)
	if got := r.session(); got.State != stateSignedIn || !got.Admin || got.Tenant != "" {
		t.Errorf("the session is %+v", got)
	}
	for _, path := range append([]string{ownUsage, otherUsage}, adminOnly...) {
		if got := r.status(path); got != http.StatusOK {
			t.Errorf("%s answered %d to an administrator", path, got)
		}
	}
}

func TestAnUnmappedAccountGetsARefusalItsSubjectAndNoData(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(stranger)
	got := r.session()
	if got.State != stateNoAccess || got.Subject != stranger || got.Admin || got.Tenant != "" {
		t.Errorf("the session is %+v", got)
	}
	for _, path := range append([]string{ownUsage}, adminOnly...) {
		if got := r.status(path); got != http.StatusForbidden {
			t.Errorf("%s answered %d to an unmapped account", path, got)
		}
	}
	if r.sourced != 0 {
		t.Errorf("a source was read %d times for an unmapped account", r.sourced)
	}
}

func TestASpoiledTokenSignsNobodyIn(t *testing.T) {
	cases := map[string]func(*rig){
		"wrong audience": func(r *rig) { r.issuer.spoil = func(c claims) { c["aud"] = "another-client" } },
		"several audiences": func(r *rig) {
			r.issuer.spoil = func(c claims) { c["aud"] = []string{testClientID, "another-client"} }
		},
		"wrong issuer": func(r *rig) { r.issuer.spoil = func(c claims) { c["iss"] = "https://issuer.example.com" } },
		"wrong nonce":  func(r *rig) { r.issuer.spoil = func(c claims) { c["nonce"] = "of-another-sign-in" } },
		"no nonce":     func(r *rig) { r.issuer.spoil = func(c claims) { delete(c, "nonce") } },
		"expired": func(r *rig) {
			r.issuer.spoil = func(c claims) { c["exp"] = time.Now().Add(-time.Second).Unix() }
		},
		"no expiry":  func(r *rig) { r.issuer.spoil = func(c claims) { delete(c, "exp") } },
		"no subject": func(r *rig) { r.issuer.spoil = func(c claims) { delete(c, "sub") } },
		"altered signature": func(r *rig) {
			r.issuer.alter = func(token string) string {
				at := strings.LastIndex(token, ".") + 1
				first := "A"
				if token[at:at+1] == first {
					first = "B"
				}
				return token[:at] + first + token[at+1:]
			}
		},
		"no signature and alg none": func(r *rig) {
			r.issuer.header = map[string]any{"alg": "none", "kid": "k1"}
			r.issuer.alter = func(token string) string { return token[:strings.LastIndex(token, ".")+1] }
		},
		// Signed well, so only the check of the algorithm refuses it.
		"another algorithm": func(r *rig) { r.issuer.header = map[string]any{"alg": "HS256", "kid": "k1"} },
		"unknown key":       func(r *rig) { r.issuer.header = map[string]any{"alg": "RS256", "kid": "k2"} },
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			r.signIn(tenantUser)
			r.newBrowser()
			spoil(r)
			r.expectRefusedSignIn(r.leave())
		})
	}
}

func TestACallbackIsRefusedUnlessThisBrowserStartedIt(t *testing.T) {
	t.Run("the state of another sign-in", func(t *testing.T) {
		r := newRig(t, nil)
		r.leave()
		r.expectRefusedSignIn(callbackPath + "?code=c1&state=another")
		if r.issuer.exchanges.Load() != 0 {
			t.Errorf("the code was sent to the issuer %d times", r.issuer.exchanges.Load())
		}
	})
	t.Run("another browser", func(t *testing.T) {
		r := newRig(t, nil)
		back := r.leave()
		r.newBrowser()
		r.expectRefusedSignIn(back)
	})
	// With no cookie the expected state is empty, and so is that of a link without one.
	t.Run("no cookie and no state", func(t *testing.T) {
		r := newRig(t, nil)
		r.expectRefusedSignIn(callbackPath + "?code=c1")
		if r.issuer.exchanges.Load() != 0 {
			t.Errorf("the code was sent to the issuer %d times", r.issuer.exchanges.Load())
		}
	})
	t.Run("too late", func(t *testing.T) {
		r := newRig(t, nil)
		back := r.leave()
		r.clock = attemptTTL
		r.expectRefusedSignIn(back)
	})
	t.Run("a changed cookie", func(t *testing.T) {
		r := newRig(t, nil)
		r.leave()
		res, _ := r.do(http.MethodGet, callbackPath+"?code=c1&state=x", map[string]string{
			"Cookie": attemptCookie + `=eyJTdGF0ZSI6IngifQ`,
		})
		if res.StatusCode != http.StatusBadRequest || r.issuer.exchanges.Load() != 0 {
			t.Errorf("answered %d after %d exchanges", res.StatusCode, r.issuer.exchanges.Load())
		}
	})
	t.Run("cancelled at the issuer", func(t *testing.T) {
		r := newRig(t, nil)
		r.expectRefusedSignIn(strings.Replace(r.leave(), "code=c1", "error=access_denied", 1))
	})
}

func TestTheClientSecretFollowsNoRedirect(t *testing.T) {
	r := newRig(t, nil)
	got := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got++ }))
	t.Cleanup(other.Close)
	r.issuer.elsewhere = other.URL
	r.expectRefusedSignIn(r.leave())
	if r.issuer.exchanges.Load() != 1 || got != 0 {
		t.Errorf("%d exchanges, and %d requests reached the address redirected to", r.issuer.exchanges.Load(), got)
	}
}

func TestAStateIsUsedOnce(t *testing.T) {
	for name, spoil := range map[string]func(claims){
		"after a sign-in":         nil,
		"after a refused sign-in": func(c claims) { c["nonce"] = "of-another-sign-in" },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			r.issuer.spoil = spoil
			back := r.leave()
			copied := r.cookies()
			if got := r.status(back); (got == http.StatusSeeOther) != (spoil == nil) {
				t.Fatalf("the first callback answered %d", got)
			}
			r.issuer.spoil = nil
			r.newBrowser()
			// Someone who copied both the link and the cookie, so neither of those refuses the replay.
			r.client.Jar.SetCookies(r.origin(), copied)
			r.expectRefusedSignIn(back)
			if got := r.issuer.exchanges.Load(); got != 1 {
				t.Errorf("the issuer was asked %d times for one sign-in", got)
			}
		})
	}
}

func TestExchangesAreBoundedAndAHangUpFreesNone(t *testing.T) {
	r := newRig(t, nil)
	r.issuer.hold, r.issuer.arrived = make(chan struct{}), make(chan struct{}, 2*maxExchanges)
	release := sync.OnceFunc(func() { close(r.issuer.hold) })
	t.Cleanup(release)
	ctx, hangUp := context.WithCancel(t.Context())
	defer hangUp()
	var clients sync.WaitGroup
	for range maxExchanges {
		r.newBrowser()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url+r.leave(), nil)
		if err != nil {
			t.Fatal(err)
		}
		client := *r.client
		clients.Go(func() {
			if res, err := client.Do(req); err == nil {
				_ = res.Body.Close()
			}
		})
		<-r.issuer.arrived
	}
	r.newBrowser()
	back := r.leave()
	if got := r.status(back); got != http.StatusServiceUnavailable {
		t.Fatalf("one sign-in too many answered %d", got)
	}
	hangUp()
	clients.Wait()
	// The server learns of a hang-up a moment later, so it is asked for a while.
	for range 20 {
		if got := r.status(back); got != http.StatusServiceUnavailable {
			t.Fatalf("after the clients hung up it answered %d, so hanging up frees the way to more exchanges", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	release()
	deadline := time.Now().Add(5 * time.Second)
	got := r.status(back)
	for ; got == http.StatusServiceUnavailable && time.Now().Before(deadline); got = r.status(back) {
		time.Sleep(10 * time.Millisecond)
	}
	if got != http.StatusSeeOther {
		t.Errorf("the turned-away sign-in answered %d when there was room again", got)
	}
}

func TestSessionsAreCapped(t *testing.T) {
	who := func(subject string) identity { return identity{subject: subject, expires: time.Now().Add(time.Hour)} }
	t.Run("one account loses its oldest", func(t *testing.T) {
		s := newSessions(time.Now)
		other, _ := s.open(who(adminUser), "")
		var ids []string
		for range maxSessionsPerSubject + 1 {
			id, ok := s.open(who(tenantUser), "")
			if !ok {
				t.Fatal("a sign-in was turned away")
			}
			ids = append(ids, id)
		}
		if _, ok := s.get(ids[0]); ok {
			t.Error("the oldest session is still open")
		}
		for _, id := range append(ids[1:], other) {
			if _, ok := s.get(id); !ok {
				t.Error("a session other than the account's oldest was ended")
			}
		}
	})
	t.Run("strangers cannot push others out", func(t *testing.T) {
		s := newSessions(time.Now)
		s.max = 2
		first, _ := s.open(who("a"), "")
		second, _ := s.open(who("b"), "")
		if _, ok := s.open(who("c"), ""); ok {
			t.Error("a session was opened above the total")
		}
		if _, ok := s.get(first); !ok {
			t.Error("someone else's session was ended for it")
		}
		if _, ok := s.open(who("c"), second); !ok {
			t.Error("a sign-in that replaces a session was turned away")
		}
	})
}

func TestAFullConsoleTurnsASignInAway(t *testing.T) {
	r := newRig(t, nil)
	r.server.sessions.max = 0
	if got := r.status(r.leave()); got != http.StatusServiceUnavailable {
		t.Errorf("the callback answered %d", got)
	}
}

func TestSwitchingAccountsEndsTheEarlierSession(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(tenantUser)
	earlier, page := r.cookies(), r.page
	r.issuer.subject = adminUser
	back := r.leave()
	started := r.cookies()
	r.newBrowser()
	for _, c := range started {
		// A browser keeps the Strict session cookie back when the issuer's site sends it here, and a cookie jar does not.
		if c.Name == attemptCookie {
			r.client.Jar.SetCookies(r.origin(), []*http.Cookie{c})
		}
	}
	if got := r.status(back); got != http.StatusSeeOther {
		t.Fatalf("the callback answered %d", got)
	}
	r.newBrowser()
	r.client.Jar.SetCookies(r.origin(), earlier)
	r.page = page
	if got := r.status(ownUsage); got != http.StatusUnauthorized {
		t.Errorf("the earlier session answered %d after its browser changed accounts", got)
	}
}

func TestARefusedSwitchKeepsTheEarlierSession(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(tenantUser)
	r.issuer.spoil = func(c claims) { c["nonce"] = "of-another-sign-in" }
	r.status(r.leave())
	if got := r.status(ownUsage); got != http.StatusOK {
		t.Errorf("the session answered %d after a sign-in that failed", got)
	}
}

func TestAPageReadsOnlyAsTheSessionItLoaded(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(tenantUser)
	old := r.page
	// Another tab signs in as someone else, and the browser's one cookie changes under the open page.
	r.signIn(adminUser)
	r.page = old
	for _, path := range append([]string{ownUsage, otherUsage, "/api/v1/tenants"}, adminOnly...) {
		if res, body := r.do(http.MethodGet, path, nil); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s answered %d %s to the page of the earlier session", path, res.StatusCode, body)
		}
	}
	if got := r.session(); !got.Admin {
		t.Errorf("the page cannot learn of the new session: %+v", got)
	}
}

func TestAStaleTabDoesNotEndTheSignInOfANewerOne(t *testing.T) {
	r := newRig(t, nil)
	stale := r.leave()
	back := r.leave()
	r.expectRefusedSignIn(stale)
	if got := r.status(back); got != http.StatusSeeOther {
		t.Errorf("the newer sign-in answered %d after a stale tab came back", got)
	}
}

func TestAWriteNeedsItsSessionsCSRFToken(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(tenantUser)
	token := r.session().CSRFToken
	first := r.client.Jar
	r.newBrowser()
	r.signIn(tenantUser)
	others := r.session().CSRFToken
	r.client.Jar, r.page = first, ""
	for name, header := range map[string]map[string]string{
		"none": nil, "wrong": {csrfHeader: "wrong"}, "empty": {csrfHeader: ""}, "another session's": {csrfHeader: others},
	} {
		// The key route is not served yet, and a write to it must already be refused for the missing token.
		for _, path := range []string{"/auth/logout", "/api/v1/tenants/team-a/keys"} {
			if res, _ := r.do(http.MethodPost, path, header); res.StatusCode != http.StatusForbidden {
				t.Errorf("a write to %s with token %q answered %d", path, name, res.StatusCode)
			}
		}
	}
	if got := r.session().State; got != stateSignedIn {
		t.Fatalf("a refused sign-out left the state %q", got)
	}
	if res, _ := r.do(http.MethodPost, "/auth/logout", map[string]string{csrfHeader: token}); res.StatusCode != http.StatusNoContent {
		t.Errorf("signing out answered %d", res.StatusCode)
	}
	if got := r.session().State; got != stateSignedOut {
		t.Errorf("the state after signing out is %q", got)
	}
}

func TestSigningOutEndsTheSessionOnTheServer(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(tenantUser)
	at, err := url.Parse(r.url)
	if err != nil {
		t.Fatal(err)
	}
	copied := r.client.Jar.Cookies(at)
	r.do(http.MethodPost, "/auth/logout", map[string]string{csrfHeader: r.session().CSRFToken})
	r.newBrowser()
	r.client.Jar.SetCookies(at, copied)
	if got := r.status(ownUsage); got != http.StatusUnauthorized {
		t.Errorf("a copied cookie answered %d after its session was signed out", got)
	}
}

func TestASessionEndsWithItsToken(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(tenantUser)
	if got := r.status(ownUsage); got != http.StatusOK {
		t.Fatalf("usage answered %d", got)
	}
	r.clock = time.Hour
	if got := r.status(ownUsage); got != http.StatusUnauthorized {
		t.Errorf("usage answered %d after the token expired", got)
	}
	if got := r.session().State; got != stateSignedOut {
		t.Errorf("the state is %q after the token expired", got)
	}
}

func TestAWithdrawnMappingEndsAccessAtOnce(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(adminUser)
	if got := r.status(adminOnly[0]); got != http.StatusOK {
		t.Fatalf("deployments answered %d", got)
	}
	r.api.me = http.StatusForbidden
	if got := r.status(adminOnly[0]); got != http.StatusForbidden {
		t.Errorf("deployments answered %d after the mapping was withdrawn", got)
	}
	r.api.me = http.StatusInternalServerError
	if got := r.status(adminOnly[0]); got != http.StatusBadGateway {
		t.Errorf("deployments answered %d with no answer from the control API", got)
	}
	if got := r.status("/auth/session"); got != http.StatusBadGateway {
		t.Errorf("the session answered %d with no answer from the control API", got)
	}
}

func TestTheBrowserChoosesNothingTheControlAPISees(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(tenantUser)
	r.api.seen = nil
	res, _ := r.do(http.MethodGet, ownUsage+"?from=2026-12-25T00:00:00Z", map[string]string{
		"Authorization": "Bearer forged", "X-Admin": "true", "X-Forwarded-User": adminUser,
	})
	if res.StatusCode != http.StatusOK || len(r.api.seen) != 1 {
		t.Fatalf("answered %d after %d requests", res.StatusCode, len(r.api.seen))
	}
	got := r.api.seen[0]
	if auth := got.Header.Values("Authorization"); len(auth) != 1 || strings.Contains(auth[0], "forged") {
		t.Errorf("the control API got the browser's own Authorization header")
	}
	for _, h := range []string{"Cookie", "X-Admin", "X-Forwarded-User"} {
		if got.Header.Get(h) != "" {
			t.Errorf("the control API got the browser's %s header", h)
		}
	}
	if got.URL.RawQuery != "from=2026-12-25T00:00:00Z" {
		t.Errorf("the window was lost: %q", got.URL.RawQuery)
	}
	if res.Header.Get("Set-Cookie") != "" {
		t.Error("an upstream set a cookie on the console's origin")
	}
}

func TestTheTokenNeverReachesTheBrowser(t *testing.T) {
	r := newRig(t, nil)
	res, _ := r.do(http.MethodGet, r.leave(), nil)
	cookies := map[string]*http.Cookie{}
	for _, c := range res.Cookies() {
		cookies[c.Name] = c
	}
	c := cookies[sessionCookie]
	if c == nil {
		t.Fatalf("no session cookie in %v", res.Header)
	}
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" {
		t.Errorf("the session cookie is %v", c)
	}
	_, body := r.do(http.MethodGet, "/auth/session", nil)
	for where, text := range map[string]string{"cookie": c.Value, "session": body} {
		if strings.Contains(text, "eyJ") || strings.Contains(text, "pat@example.com") {
			t.Errorf("the %s holds a token or an address", where)
		}
	}
}

func TestOnlyTheReadsThePageMakesAreServed(t *testing.T) {
	r := newRig(t, nil)
	r.signIn(adminUser)
	for _, path := range []string{
		gatewayRoute, "/k8s/api/v1/secrets", "/k8s" + inferenceDeploymentsPath + "/x", "/prom/api/v1/admin/tsdb/snapshot",
		"/api/v1/audit", "/api/v1/key-snapshot", "/api/v1/tenants/team-a%2F..%2F..%2Fkey-snapshot%3F/usage", "/auth/nothing",
	} {
		if got := r.status(path); got != http.StatusNotFound {
			t.Errorf("%s answered %d", path, got)
		}
	}
}

func TestATenantsDeploymentsAndAuditAreReadAsThePersonWhoAsks(t *testing.T) {
	r := newRig(t, nil)
	paths := []string{"/api/v1/tenants/team-a/deployments", "/api/v1/tenants/team-a/audit?before=41"}
	for _, path := range append([]string{"/api/v1/audit/recent"}, paths...) {
		if got := r.status(path); got != http.StatusUnauthorized {
			t.Errorf("%s answered %d to nobody", path, got)
		}
	}
	r.signIn(tenantUser)
	for _, path := range paths {
		if got := r.status(path); got != http.StatusOK {
			t.Errorf("%s answered %d to its own tenant", path, got)
		}
		if got := r.status(strings.Replace(path, "team-a", "team-b", 1)); got != http.StatusForbidden {
			t.Errorf("%s of another tenant answered %d", path, got)
		}
		if got := r.status(strings.Replace(path, "team-a", "team-a%2F..%2Fteam-b", 1)); got != http.StatusNotFound {
			t.Errorf("%s of a name that is no tenant's answered %d", path, got)
		}
	}
	if _, body := r.do(http.MethodGet, paths[1], nil); !strings.Contains(body, `"before":"41"`) {
		t.Errorf("the page's place in the log did not reach the control API: %s", body)
	}
	if got := r.status("/api/v1/audit/recent"); got != http.StatusForbidden {
		t.Errorf("every tenant's log answered %d to a tenant user", got)
	}
	// The page tells an outage of the cluster from one of the control API by this code.
	r.api.clusterDown = true
	if res, body := r.do(http.MethodGet, paths[0], nil); res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "cluster_unreachable") {
		t.Errorf("an unreachable cluster was told as %d %s", res.StatusCode, body)
	}
}

func TestSignedOutReadsNothing(t *testing.T) {
	r := newRig(t, nil)
	for _, path := range append([]string{ownUsage, "/api/v1/tenants"}, adminOnly...) {
		if got := r.status(path); got != http.StatusUnauthorized {
			t.Errorf("%s answered %d to nobody", path, got)
		}
	}
	if len(r.api.seen) != 0 || r.sourced != 0 {
		t.Errorf("an upstream was asked for nobody: %d, %d", len(r.api.seen), r.sourced)
	}
}

func TestDisabledSignInServesThePageAndNoData(t *testing.T) {
	r := newRig(t, func(c *Config) { *c = Config{Files: c.Files, KubernetesURL: c.KubernetesURL} })
	if got := r.session().State; got != stateDisabled {
		t.Errorf("the state is %q", got)
	}
	if _, body := r.do(http.MethodGet, "/", nil); body != "the page" {
		t.Errorf("the page is %q", body)
	}
	for _, path := range append([]string{ownUsage, "/auth/login", callbackPath}, adminOnly...) {
		if got := r.status(path); got != http.StatusServiceUnavailable {
			t.Errorf("%s answered %d", path, got)
		}
	}
	if r.sourced != 0 {
		t.Error("a source was read with sign-in disabled")
	}
}

func TestValidateRefusesAnUnsafeConfiguration(t *testing.T) {
	good := Config{
		SignIn: true, ClientID: "id", ClientSecret: "secret", PublicURL: "https://console.example.com",
		ControlAPIURL: "https://control-api.example.com",
	}
	for name, tc := range map[string]struct {
		change func(*Config)
		ok     bool
	}{
		"https everywhere":                {func(*Config) {}, true},
		"this machine":                    {func(c *Config) { c.PublicURL, c.ControlAPIURL = "http://localhost:8090", "http://127.0.0.1:8080" }, true},
		"plaintext control API, asked":    {func(c *Config) { c.ControlAPIURL, c.ControlAPIPlaintext = "http://control-api:8080", true }, true},
		"plaintext control API, unasked":  {func(c *Config) { c.ControlAPIURL = "http://control-api:8080" }, false},
		"no control API":                  {func(c *Config) { c.ControlAPIURL = "" }, false},
		"no client":                       {func(c *Config) { c.ClientID = "" }, false},
		"no secret":                       {func(c *Config) { c.ClientSecret = "" }, false},
		"plaintext page":                  {func(c *Config) { c.PublicURL = "http://console.example.com" }, false},
		"a page below a path":             {func(c *Config) { c.PublicURL = "https://example.com/console" }, false},
		"disabled needs nothing else set": {func(c *Config) { *c = Config{} }, true},
	} {
		cfg := good
		tc.change(&cfg)
		if err := cfg.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}
