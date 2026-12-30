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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrKeyStoreUnavailable reports that the api-keys Secret could not be read, which is a different fact from
// a key that is not in it.
//
// It exists because the two used to collapse into one boolean.
// A Secret the gateway could not read — RBAC revoked, the object deleted, the apiserver briefly unreachable
// — answered every request 401, so a caller with a perfectly valid key was told their credential was wrong.
// That sends an operator to rotate keys while the actual fault is on the cluster, and it does so uniformly
// for every tenant at once, which is the shape of an outage rather than of an auth failure.
var ErrKeyStoreUnavailable = errors.New("api-keys secret could not be read")

// HashedKeyPrefix marks an api-keys Secret entry whose name is the SHA-256 of a key rather than the key itself.
//
// The control API writes only these, so a read of the Secret does not hand anyone a usable credential.
// Entries without the prefix are the hand-made plaintext form, which keeps working unchanged.
const HashedKeyPrefix = "sha256-"

// HashedKeyEntry is the Secret entry name under which a key is stored by its hash.
func HashedKeyEntry(key string) string {
	sum := sha256.Sum256([]byte(key))
	return HashedKeyPrefix + hex.EncodeToString(sum[:])
}

// resolveTenant maps the request's Bearer API key to a tenant via the api-keys Secret.
//
// A key is looked up by its hash first and then as plaintext.
// The plaintext lookup skips hashed entries, because otherwise a caller presenting an entry's name would authenticate
// with the hash alone, and the hash is exactly what the Secret is allowed to reveal.
//
// It returns ok=false for a missing or unknown key, and ErrKeyStoreUnavailable when the answer could not be
// established at all.
func (s *Server) resolveTenant(ctx context.Context, r *http.Request) (string, bool, error) {
	h := r.Header.Get("Authorization")
	// Split the header into scheme and credential on the first space.
	scheme, credential, found := strings.Cut(h, " ")
	// HTTP auth schemes are case-insensitive per RFC 7235, so compare with EqualFold.
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false, nil
	}
	key := strings.TrimSpace(credential)
	if key == "" {
		return "", false, nil
	}
	return s.tenantOfCredential(ctx, key)
}

// tenantOfCredential looks key up in the api-keys Secret and returns the tenant it belongs to.
//
// It is the one place in the gateway that reads a cached object without a copy.
// That keeps what one lookup allocates the same however many keys the platform holds, for a key that is in the
// Secret and for one that is not.
//
// The Secret read here is the cache's own object, shared with every other request.
// So it is only read, nothing of it is kept, and what leaves is a new string and never the entry's bytes.
// TestOnlyTheKeyLookupReadsTheCacheWithoutACopy holds this function to that shape.
func (s *Server) tenantOfCredential(ctx context.Context, key string) (string, bool, error) {
	var sec corev1.Secret
	name := types.NamespacedName{Name: s.APIKeySecret, Namespace: s.Namespace}
	if err := s.Client.Get(ctx, name, &sec, client.UnsafeDisableDeepCopy); err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrKeyStoreUnavailable, err)
	}
	hashed := HashedKeyEntry(key)
	if len(sec.Data[hashed]) > 0 {
		return string(sec.Data[hashed]), true, nil
	}
	if strings.HasPrefix(key, HashedKeyPrefix) {
		return "", false, nil
	}
	return string(sec.Data[key]), len(sec.Data[key]) > 0, nil
}
