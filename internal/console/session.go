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

	// Both caps are settings, not measurements: a session is a token of a few KiB, and anyone with an account at the issuer can open one.
	maxSessionsPerSubject = 5
	maxSessions           = 10000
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
	// Replaces is the session the browser had when it left.
	// It is noted then, because the browser holds the Strict cookie back when the issuer's site sends it to the callback.
	Replaces string
}

// session is one signed-in browser.
// It says who signed in and nothing of what they may do; that is asked of the control API each time.
type session struct {
	identity
	csrf string
	// order counts up, so the oldest session of an account is known however long its token lasts.
	order uint64
	// life ends with the session, so a reply that is streaming when someone signs out stops with it.
	life  context.Context
	close context.CancelFunc
}

// sessions holds what must stay on the server: the ID tokens, and which attempts were already used.
type sessions struct {
	mu   sync.Mutex
	now  func() time.Time
	byID map[string]session
	used map[string]time.Time
	max  int
	last uint64
	// chats counts the replies each account has running.
	chats map[string]int
}

func newSessions(now func() time.Time) *sessions {
	return &sessions{now: now, byID: map[string]session{}, used: map[string]time.Time{}, max: maxSessions, chats: map[string]int{}}
}

// spend marks an attempt as used, and says whether it still was free.
// It is called with an exchange's slot held, which bounds how fast this map can grow.
func (s *sessions) spend(a attempt) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, expires := range s.used {
		if !now.Before(expires) {
			delete(s.used, k)
		}
	}
	if _, replayed := s.used[a.State]; replayed {
		return false
	}
	s.used[a.State] = a.Expires
	return true
}

// open starts a session for a verified identity in place of the one its browser had.
// An account over its cap loses its own oldest session.
// Over the total the newcomer is turned away, because ending another's session would let strangers sign everyone out.
func (s *sessions) open(who identity, replaces string) (id string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop(replaces)
	now := s.now()
	own, oldest := 0, ""
	// Expired sessions are swept here rather than by a timer, because only opening one makes the map grow.
	for k, v := range s.byID {
		switch {
		case !now.Before(v.expires):
			s.drop(k)
		case v.subject == who.subject:
			own++
			if oldest == "" || v.order < s.byID[oldest].order {
				oldest = k
			}
		}
	}
	if own >= maxSessionsPerSubject {
		s.drop(oldest)
	}
	if len(s.byID) >= s.max {
		return "", false
	}
	s.last++
	id = rand.Text()
	life, closeLife := context.WithCancel(context.Background())
	s.byID[id] = session{identity: who, csrf: rand.Text(), order: s.last, life: life, close: closeLife}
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
	s.drop(id)
}

// drop is the only way a session leaves the map, so that none leaves with a reply still running; the caller holds mu.
func (s *sessions) drop(id string) {
	if v, ok := s.byID[id]; ok {
		v.close()
		delete(s.byID, id)
	}
}

// startChat takes one of the account's places for a running reply, or says that none is free.
func (s *sessions) startChat(subject string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.chats[subject] >= maxChatsPerSubject {
		return false
	}
	s.chats[subject]++
	return true
}

func (s *sessions) endChat(subject string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.chats[subject]--; s.chats[subject] == 0 {
		delete(s.chats, subject)
	}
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
