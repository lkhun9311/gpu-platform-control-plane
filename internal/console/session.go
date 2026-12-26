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
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

const (
	// The __Host- prefix makes the browser refuse the cookie unless it is Secure, for this host only and for every path, so a sibling host cannot plant one.
	sessionCookie = "__Host-console-session"
	attemptCookie = "__Host-console-sign-in"

	// attemptTTL is how long someone may take on the issuer's pages; a setting, not a measurement.
	attemptTTL = 10 * time.Minute
)

// attempt is one sign-in between leaving for the issuer and coming back.
//
// It travels in the browser's cookie, sealed, instead of in this process's memory: starting a sign-in needs no identity,
// so anyone could otherwise fill that memory.
type attempt struct {
	State    string
	Nonce    string
	Verifier string
	Expires  time.Time
}

// session is one signed-in browser.
// It says who signed in and nothing of what they may do; that is asked of the control API each time.
type session struct {
	identity
	csrf string
}

// sessions holds what must stay on the server: the ID tokens, and which attempts were already used.
type sessions struct {
	mu   sync.Mutex
	now  func() time.Time
	byID map[string]session
	used map[string]time.Time
}

func newSessions(now func() time.Time) *sessions {
	return &sessions{now: now, byID: map[string]session{}, used: map[string]time.Time{}}
}

// open starts a session for a verified identity, once per attempt.
// The attempt is spent here and not when the callback arrives, so only a verified sign-in takes memory.
func (s *sessions) open(a attempt, who identity) (id string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	// Swept here rather than by a timer, because only opening a session makes either map grow.
	for k, v := range s.byID {
		if !now.Before(v.expires) {
			delete(s.byID, k)
		}
	}
	for k, expires := range s.used {
		if !now.Before(expires) {
			delete(s.used, k)
		}
	}
	if _, replayed := s.used[a.State]; replayed {
		return "", false
	}
	s.used[a.State] = a.Expires
	id = rand.Text()
	s.byID[id] = session{identity: who, csrf: rand.Text()}
	return id, true
}

func (s *sessions) get(id string) (session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.byID[id]
	if !ok || !s.now().Before(v.expires) {
		return session{}, false
	}
	return v, true
}

func (s *sessions) end(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, id)
}

// seal encrypts an attempt so that the browser can neither read nor change it.
func seal(aead cipher.AEAD, a attempt) (string, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, raw, nil)), nil
}

func unseal(aead cipher.AEAD, value string) (attempt, bool) {
	sealed, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return attempt{}, false
	}
	raw, err := aead.Open(nil, nil, sealed, nil)
	if err != nil {
		return attempt{}, false
	}
	var a attempt
	return a, json.Unmarshal(raw, &a) == nil
}

// setCookie writes a cookie no script can read.
// A maxAge below zero deletes it.
func setCookie(w http.ResponseWriter, name, value string, maxAge int, site http.SameSite) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: maxAge, Secure: true, HttpOnly: true, SameSite: site,
	})
}
