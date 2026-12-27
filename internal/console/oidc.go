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
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxAnswerBytes bounds what is read from the issuer and from the control API's identity answer, which are both small.
const maxAnswerBytes = 1 << 20

// Provider is an OpenID Connect issuer and the three endpoints a sign-in uses.
type Provider struct {
	Issuer   string
	AuthURL  string
	TokenURL string
	KeysURL  string
}

// Google is the one issuer the console signs people in with.
// The endpoints are those of its discovery document, written here so that no answer from the network chooses where the client secret is sent.
var Google = Provider{
	Issuer:   "https://accounts.google.com",
	AuthURL:  "https://accounts.google.com/o/oauth2/v2/auth",
	TokenURL: "https://oauth2.googleapis.com/token",
	KeysURL:  "https://www.googleapis.com/oauth2/v3/certs",
}

// identity is what a verified ID token says, and the token itself.
type identity struct {
	token   string
	subject string
	expires time.Time
}

// signInURL is where the browser is sent to sign in.
func (s *Server) signInURL(a attempt) string {
	challenge := sha256.Sum256([]byte(a.Verifier))
	q := url.Values{
		"client_id":     {s.cfg.ClientID},
		"redirect_uri":  {s.redirectURI()},
		"response_type": {"code"},
		// Google's documentation asks for profile or email beside openid; the address is neither read nor shown here.
		"scope":                 {"openid email"},
		"state":                 {a.State},
		"nonce":                 {a.Nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
		// Someone whose account has no access must be able to choose another, which a silent sign-in would not offer.
		"prompt": {"select_account"},
	}
	return s.cfg.Provider.AuthURL + "?" + q.Encode()
}

// redeem exchanges an authorization code for an ID token and verifies it.
func (s *Server) redeem(ctx context.Context, code string, a attempt) (identity, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {s.redirectURI()},
		"client_id":     {s.cfg.ClientID},
		"client_secret": {s.cfg.ClientSecret},
		"code_verifier": {a.Verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.Provider.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return identity{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var answer struct {
		IDToken string `json:"id_token"`
	}
	if err := getJSON(s.issuer, req, &answer); err != nil {
		return identity{}, fmt.Errorf("exchange the code: %w", err)
	}
	return s.verify(ctx, answer.IDToken, a.Nonce)
}

// verify checks an ID token as the issuer's documentation asks, and that it answers this sign-in and no other.
//
// The control API verifies the same token again on every request, so this check protects the session and not the data:
// without it a token could be planted in someone's session.
func (s *Server) verify(ctx context.Context, token, nonce string) (identity, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return identity{}, errors.New("the ID token is not a signed JWT")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodePart(parts[0], &header); err != nil {
		return identity{}, fmt.Errorf("the ID token's header: %w", err)
	}
	// The one algorithm Google signs with, fixed here because a token that chooses its own could choose none.
	if header.Alg != "RS256" {
		return identity{}, errors.New("the ID token is not signed with RS256")
	}
	key, err := s.issuerKey(ctx, header.Kid)
	if err != nil {
		return identity{}, err
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return identity{}, errors.New("the ID token's signature is not base64url")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature); err != nil {
		return identity{}, errors.New("the ID token's signature does not verify")
	}
	var claims struct {
		Issuer   string `json:"iss"`
		Audience any    `json:"aud"`
		Subject  string `json:"sub"`
		Nonce    string `json:"nonce"`
		Expires  int64  `json:"exp"`
	}
	if err := decodePart(parts[1], &claims); err != nil {
		return identity{}, fmt.Errorf("the ID token's claims: %w", err)
	}
	expires := time.Unix(claims.Expires, 0)
	switch {
	case claims.Issuer != s.cfg.Provider.Issuer:
		return identity{}, errors.New("the ID token is of another issuer")
	// A list of audiences is refused too, because another recipient of the token could then present it as its own.
	case claims.Audience != s.cfg.ClientID:
		return identity{}, errors.New("the ID token is for another client")
	case !s.now().Before(expires):
		return identity{}, errors.New("the ID token has expired")
	case subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(nonce)) != 1:
		return identity{}, errors.New("the ID token answers another sign-in")
	case claims.Subject == "":
		return identity{}, errors.New("the ID token names nobody")
	}
	return identity{token: token, subject: claims.Subject, expires: expires}, nil
}

// issuerKey fetches the issuer's key with this ID.
// It is asked once per sign-in and not cached, because a sign-in calls the issuer anyway and a cache would need a rule for rotated keys.
func (s *Server) issuerKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.Provider.KeysURL, nil)
	if err != nil {
		return nil, err
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := getJSON(s.issuer, req, &set); err != nil {
		return nil, fmt.Errorf("read the issuer's keys: %w", err)
	}
	for _, k := range set.Keys {
		if k.Kid != kid || k.Kty != "RSA" {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		if errN != nil || errE != nil || len(e) == 0 || len(e) > 4 {
			return nil, errors.New("the issuer's key is not readable")
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}, nil
	}
	return nil, errors.New("the issuer has no key with the ID token's key ID")
}

func decodePart(part string, into any) error {
	raw, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return errors.New("not base64url")
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return errors.New("not the expected JSON")
	}
	return nil
}

// getJSON sends req and decodes a 200 answer.
// An error carries the status and never the body, because the errors are logged and the body could repeat a code or a token.
func getJSON(client *http.Client, req *http.Request, into any) error {
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return &statusError{res.StatusCode}
	}
	return json.NewDecoder(io.LimitReader(res.Body, maxAnswerBytes)).Decode(into)
}

type statusError struct{ status int }

func (e *statusError) Error() string { return fmt.Sprintf("answered %d", e.status) }
