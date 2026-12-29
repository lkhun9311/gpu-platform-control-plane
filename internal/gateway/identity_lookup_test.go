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
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// policyByScan is the lookup as it was before the index: read every policy and keep the tenant's oldest.
// It is the oracle the indexed lookup is compared with, so it must not share code with policyForTenant.
func policyByScan(ctx context.Context, c client.Reader, tenant string) (string, error) {
	var list platformv1.GPUQuotaPolicyList
	if err := c.List(ctx, &list); err != nil {
		return "", err
	}
	name, found := "", false
	var created metav1.Time
	for i := range list.Items {
		p := &list.Items[i]
		if p.Spec.Tenant != tenant {
			continue
		}
		earlier := p.CreationTimestamp.Before(&created) || (p.CreationTimestamp.Equal(&created) && p.Name < name)
		if !found || earlier {
			name, created, found = p.Name, p.CreationTimestamp, true
		}
	}
	if !found {
		return "", ErrNoPolicy
	}
	return name, nil
}

// bytesPerCall is the heap a call of f allocates, averaged over many calls.
// The whole process is counted, so the informers' own small allocations are in it; the callers leave room for them.
func bytesPerCall(f func()) uint64 {
	const calls = 500
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range calls {
		f()
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / calls
}

// The rules of this file are checked against the cache the gateway runs on, over a real API server, in one
// test so the server starts once.
//
// Mutations that turn a part red are named at each part.
func TestIdentityLookupThroughTheGatewayCache(t *testing.T) {
	e := startIdentityEnv(t)
	ctx := context.Background()

	// Mutation that turns this red: take client.UnsafeDisableDeepCopy out of tenantOfCredential.
	t.Run("a key lookup allocates no more with 7000 keys than with 10", func(t *testing.T) {
		cost := map[int]uint64{}
		for _, keys := range []int{10, 7000} {
			e.setKeys(t, keys)
			r := bearer(benchKey(keys - 1))
			cost[keys] = bytesPerCall(func() {
				if _, ok, err := e.s.resolveTenant(ctx, r); err != nil || !ok {
					t.Fatalf("the key was not resolved: %v %v", ok, err)
				}
			})
		}
		t.Logf("bytes per key lookup: %d at 10 keys, %d at 7000 keys", cost[10], cost[7000])
		// A copy of 7000 entries is several hundred kilobytes, so twice the small case is far below it and far above noise.
		if cost[7000] > 2*cost[10] {
			t.Errorf("a key lookup allocated %d B with 7000 keys and %d B with 10: it grows with the number of keys", cost[7000], cost[10])
		}
	})

	// Mutation that turns this red: take client.MatchingFields out of policyForTenant.
	t.Run("a policy lookup allocates no more with 1000 policies than with 10", func(t *testing.T) {
		cost := map[int]uint64{}
		for _, policies := range []int{10, 1000} {
			e.setPolicies(t, policies)
			tenant := benchTenant(policies - 1)
			cost[policies] = bytesPerCall(func() {
				if _, err := e.s.policyForTenant(ctx, tenant); err != nil {
					t.Fatalf("the policy was not found: %v", err)
				}
			})
		}
		t.Logf("bytes per policy lookup: %d at 10 policies, %d at 1000 policies", cost[10], cost[1000])
		if cost[1000] > 2*cost[10] {
			t.Errorf("a policy lookup allocated %d B with 1000 policies and %d B with 10: it grows with the number of policies", cost[1000], cost[10])
		}
		e.setPolicies(t, 0)
	})

	// Mutations that turn a row red: look the plaintext entry up first, drop the refusal of a key that names a hashed
	// entry, or accept an entry with an empty value.
	t.Run("the same tenant is chosen for hashed and plaintext entries", func(t *testing.T) {
		e.setSecret(t, map[string][]byte{
			HashedKeyEntry("both"):   []byte("by-hash"),
			"both":                   []byte("by-plaintext"),
			"plain":                  []byte("team-plain"),
			HashedKeyEntry("hashed"): []byte("team-hashed"),
			HashedKeyEntry("empty"):  {},
			"empty":                  []byte("team-fallback"),
			"blank":                  {},
		})
		for key, want := range map[string]string{
			"both":                   "by-hash",
			"plain":                  "team-plain",
			"hashed":                 "team-hashed",
			"empty":                  "team-fallback",
			"blank":                  "",
			"unknown":                "",
			HashedKeyEntry("hashed"): "",
		} {
			tenant, ok, err := e.s.resolveTenant(ctx, bearer(key))
			if err != nil || tenant != want || ok != (want != "") {
				t.Errorf("key %q: got %q %v %v, want %q", key, tenant, ok, err, want)
			}
		}
	})

	// The Secret the lookups read is the cache's own, so a lookup that wrote to it would change what every later
	// request reads.
	// Mutation that turns this red: write to sec.Data in tenantOfCredential.
	t.Run("lookups leave the cached secret as it was", func(t *testing.T) {
		key := types.NamespacedName{Name: identitySecret, Namespace: identityNamespace}
		var before, after corev1.Secret
		if err := e.s.Client.Get(ctx, key, &before); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"both", "plain", "hashed", "empty", "blank", "unknown", HashedKeyEntry("hashed")} {
			if _, _, err := e.s.resolveTenant(ctx, bearer(k)); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.s.Client.Get(ctx, key, &after); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before.Data, after.Data) || before.ResourceVersion != after.ResourceVersion {
			t.Errorf("the cached secret changed under lookups: %d entries before, %d after", len(before.Data), len(after.Data))
		}
	})

	// The cache replaces the Secret on every write while requests read it.
	// Run with -race, this is what would catch a lookup that writes to the shared object.
	t.Run("lookups race no write of the secret", func(t *testing.T) {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					if _, _, err := e.s.resolveTenant(ctx, bearer("plain")); err != nil {
						t.Errorf("lookup during a write: %v", err)
						return
					}
				}
			})
		}
		for i := range 20 {
			e.setSecret(t, map[string][]byte{"plain": []byte(fmt.Sprintf("team-%d", i))})
		}
		close(stop)
		wg.Wait()
	})

	// Mutation that turns this red: remember a resolved key in the Server and answer from that.
	t.Run("a revoked key is refused by the next request once the cache shows the change", func(t *testing.T) {
		e.setSecret(t, map[string][]byte{HashedKeyEntry("leaving"): []byte("team-a"), HashedKeyEntry("staying"): []byte("team-a")})
		if tenant, ok, err := e.s.resolveTenant(ctx, bearer("leaving")); err != nil || !ok || tenant != "team-a" {
			t.Fatalf("before the revoke: %q %v %v", tenant, ok, err)
		}
		e.setSecret(t, map[string][]byte{HashedKeyEntry("staying"): []byte("team-a")})
		if tenant, ok, err := e.s.resolveTenant(ctx, bearer("leaving")); err != nil || ok || tenant != "" {
			t.Errorf("after the revoke: %q %v %v, want a refusal", tenant, ok, err)
		}
		if tenant, ok, err := e.s.resolveTenant(ctx, bearer("staying")); err != nil || !ok || tenant != "team-a" {
			t.Errorf("the key that stayed: %q %v %v", tenant, ok, err)
		}
	})

	// Mutations that turn this red: select by another field than spec.tenant, or drop olderPolicy's name tie-break.
	t.Run("the same policy is chosen as a scan of every policy chooses", func(t *testing.T) {
		mk := func(name, tenant string) {
			p := benchPolicy(0)
			p.Name, p.Spec.Tenant = name, tenant
			if err := e.direct.Create(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		// The API server stamps creation to the second, so three made at once tie and one made later does not.
		mk("dup-c", "twice")
		mk("dup-a", "twice")
		mk("dup-b", "twice")
		mk("solo", "once")
		mk("other-tenant", "twice-over")
		time.Sleep(1100 * time.Millisecond)
		mk("aaa-later", "twice")
		e.eventually(t, "the cache holds the six policies", func() bool {
			var list platformv1.GPUQuotaPolicyList
			return e.s.Client.List(ctx, &list) == nil && len(list.Items) == 6
		})
		for _, tenant := range []string{"twice", "once", "twice-over", "nobody", "twic", ""} {
			want, wantErr := policyByScan(ctx, e.s.Client, tenant)
			got, err := e.s.policyForTenant(ctx, tenant)
			if !errors.Is(err, wantErr) || (err == nil && got.Name != want) {
				t.Errorf("tenant %q: got %v %v, the scan chose %q %v", tenant, got, err, want, wantErr)
			}
		}
		// The later policy sorts first by name, so a lookup that ignored creation time would choose it.
		if got, err := e.s.policyForTenant(ctx, "twice"); err != nil || got.Name == "aaa-later" {
			t.Errorf("tenant twice: got %v %v, want one of the three made first", got, err)
		}
		// A policy handed out is the caller's own, so changing it must not reach the cache.
		got, err := e.s.policyForTenant(ctx, "once")
		if err != nil {
			t.Fatal(err)
		}
		got.Spec.TargetNamespace = "changed-by-a-caller"
		if again, err := e.s.policyForTenant(ctx, "once"); err != nil || again.Spec.TargetNamespace == "changed-by-a-caller" {
			t.Errorf("a caller's change to its policy reached the cache: %v %v", again, err)
		}
	})

	// This part is last because it removes the Secret.
	// Mutation that turns this red: answer ok=false with a nil error when the Secret cannot be read.
	t.Run("a deleted secret is an unreadable key store and not an unknown key", func(t *testing.T) {
		sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: identitySecret, Namespace: identityNamespace}}
		if err := e.direct.Delete(ctx, sec); err != nil {
			t.Fatal(err)
		}
		e.eventually(t, "the cache drops the secret", func() bool {
			return e.s.Client.Get(ctx, client.ObjectKeyFromObject(sec), &corev1.Secret{}) != nil
		})
		if tenant, ok, err := e.s.resolveTenant(ctx, bearer("staying")); !errors.Is(err, ErrKeyStoreUnavailable) || ok || tenant != "" {
			t.Errorf("got %q %v %v, want ErrKeyStoreUnavailable", tenant, ok, err)
		}
	})
}

// Two policies of one tenant made in the same instant are told apart by name alone.
// A real API server cannot be made to tie on demand, so this row sets the times by hand.
// Mutation that turns this red: return false from olderPolicy on a tie.
func TestTiedPoliciesOfATenantAreChosenByName(t *testing.T) {
	at := metav1.NewTime(time.Unix(1_700_000_000, 0))
	policy := func(name, tenant string, created metav1.Time) *platformv1.GPUQuotaPolicy {
		return &platformv1.GPUQuotaPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: created},
			Spec: platformv1.GPUQuotaPolicySpec{Tenant: tenant}}
	}
	c := fake.NewClientBuilder().WithScheme(plainScheme(t)).
		WithIndex(&platformv1.GPUQuotaPolicy{}, PolicyTenantIndex, PolicyTenantIndexer).
		WithObjects(policy("m", "t", at), policy("b", "t", at), policy("z", "t", at),
			policy("a", "t", metav1.NewTime(at.Add(time.Second))), policy("0", "other", metav1.NewTime(at.Add(-time.Hour)))).Build()
	got, err := (&Server{Client: c}).policyForTenant(context.Background(), "t")
	if err != nil || got.Name != "b" {
		t.Errorf("got %v %v, want policy b", got, err)
	}
}

// The index selects, and the lookup still checks the tenant of what it was handed.
// Here the index is wrong on purpose and files every policy under every tenant.
// Mutation that turns this red: drop the Spec.Tenant comparison from policyForTenant.
func TestAPolicyTheIndexHandsOverForAnotherTenantIsNotUsed(t *testing.T) {
	old := metav1.NewTime(time.Unix(1_600_000_000, 0))
	c := fake.NewClientBuilder().WithScheme(plainScheme(t)).
		WithIndex(&platformv1.GPUQuotaPolicy{}, PolicyTenantIndex, func(client.Object) []string { return []string{"mine", "theirs"} }).
		WithObjects(
			&platformv1.GPUQuotaPolicy{ObjectMeta: metav1.ObjectMeta{Name: "a-theirs", CreationTimestamp: old},
				Spec: platformv1.GPUQuotaPolicySpec{Tenant: "theirs"}},
			&platformv1.GPUQuotaPolicy{ObjectMeta: metav1.ObjectMeta{Name: "b-mine", CreationTimestamp: metav1.NewTime(old.Add(time.Hour))},
				Spec: platformv1.GPUQuotaPolicySpec{Tenant: "mine"}}).Build()
	got, err := (&Server{Client: c}).policyForTenant(context.Background(), "mine")
	if err != nil || got.Name != "b-mine" {
		t.Errorf("got %v %v, want the tenant's own policy b-mine", got, err)
	}
	if got, err := (&Server{Client: c}).policyForTenant(context.Background(), "nobody"); !errors.Is(err, ErrNoPolicy) {
		t.Errorf("got %v %v for a tenant with no policy, want ErrNoPolicy", got, err)
	}
}

// plainScheme is newSchemeForTest without Gomega, for tests outside the suite.
func plainScheme(t *testing.T) *k8sruntime.Scheme {
	t.Helper()
	scheme := k8sruntime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

// noCopyReader is the one function allowed to read the cache without a copy.
const noCopyReader = "tenantOfCredential"

// A cached object read without a copy is shared with every other reader, so one function may do it, and that
// function may only read the Secret's entries and return values that share nothing with them.
//
// The rule is checked on the source, because a write to the shared object corrupts the cache for later requests
// and no test of one request's answer would see it.
// Mutations that turn this red: pass client.UnsafeDisableDeepCopy to any other read in internal/gateway or
// cmd/gateway, set the cache-wide option in NewCache, return sec.Data's bytes, or assign to sec.Data.
func TestOnlyTheKeyLookupReadsTheCacheWithoutACopy(t *testing.T) {
	fset := token.NewFileSet()
	var reader *ast.FuncDecl
	for _, dir := range []string{".", filepath.Join("..", "..", "cmd", "gateway")} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no Go files in %s: %v", dir, err)
		}
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range f.Decls {
				fn, isFunc := decl.(*ast.FuncDecl)
				inReader := isFunc && fn.Name.Name == noCopyReader && dir == "."
				if inReader {
					reader = fn
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok && strings.Contains(id.Name, "DisableDeepCopy") && !inReader {
						t.Errorf("%s: %s is used outside %s", fset.Position(id.Pos()), id.Name, noCopyReader)
					}
					return true
				})
			}
		}
	}
	if reader == nil {
		t.Fatalf("no function %s in internal/gateway", noCopyReader)
	}
	for _, problem := range readsOnly(fset, reader) {
		t.Error(problem)
	}
}

// readsOnly lists everything in fn that could write to the shared Secret or let part of it out.
func readsOnly(fset *token.FileSet, fn *ast.FuncDecl) []string {
	var bad []string
	refuse := func(n ast.Node, format string, args ...any) {
		bad = append(bad, fmt.Sprintf("%s: %s ", fset.Position(n.Pos()), fn.Name.Name)+fmt.Sprintf(format, args...))
	}
	var results []string
	for _, f := range fn.Type.Results.List {
		results = append(results, fmt.Sprint(f.Type))
	}
	// A string is a copy of the entry's bytes; a slice, map or pointer would be the cache's own memory.
	if got := strings.Join(results, ","); got != "string,bool,error" {
		refuse(fn, "returns (%s), want (string,bool,error)", got)
	}
	// Each call the function may make, by how it is written.
	// None of them keeps its argument or writes through it.
	allowed := map[string]bool{"s.Client.Get": true, "HashedKeyEntry": true, "strings.HasPrefix": true, "fmt.Errorf": true,
		"string": true, "len": true}
	// stack is the path from the body to the node, so a use of the Secret is judged by what encloses it.
	var stack []ast.Node
	up := func(k int) ast.Node {
		if len(stack) <= k {
			return nil
		}
		return stack[len(stack)-1-k]
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		switch v := n.(type) {
		case *ast.CallExpr:
			if name := dottedName(v.Fun); !allowed[name] {
				refuse(n, "calls %s, which is not known to leave the shared Secret alone", name)
			}
		case *ast.FuncLit, *ast.GoStmt, *ast.DeferStmt, *ast.RangeStmt, *ast.IncDecStmt:
			refuse(n, "holds a %T, which this check cannot follow", n)
		case *ast.AssignStmt:
			for _, lhs := range v.Lhs {
				if _, plain := lhs.(*ast.Ident); !plain {
					refuse(n, "assigns to %s; it may assign only to its own variables", dottedName(lhs))
				}
			}
			for _, rhs := range v.Rhs {
				// The read itself yields only an error, so it is the one right-hand side that may name the Secret.
				if call, isCall := rhs.(*ast.CallExpr); isCall && dottedName(call.Fun) == "s.Client.Get" {
					continue
				}
				if mentions(rhs, "sec") {
					refuse(n, "keeps part of the shared Secret in a variable")
				}
			}
		case *ast.Ident:
			if v.Name != "sec" {
				break
			}
			switch p := up(1).(type) {
			case *ast.ValueSpec:
				// Its declaration.
			case *ast.UnaryExpr:
				// &sec, which only the read into it may take.
				call, isCall := up(2).(*ast.CallExpr)
				if p.Op != token.AND || !isCall || dottedName(call.Fun) != "s.Client.Get" {
					refuse(n, "takes the Secret's address outside the read")
				}
			case *ast.SelectorExpr:
				// sec.Data[...], and that only inside string() or len().
				idx, isIndex := up(2).(*ast.IndexExpr)
				call, isCall := up(3).(*ast.CallExpr)
				if p.Sel.Name != "Data" || !isIndex || idx.X != ast.Expr(p) || !isCall ||
					(dottedName(call.Fun) != "string" && dottedName(call.Fun) != "len") {
					refuse(n, "uses the Secret other than as string(sec.Data[k]) or len(sec.Data[k])")
				}
			default:
				refuse(n, "uses the Secret in a %T", p)
			}
		}
		return true
	})
	return bad
}

// dottedName writes a dotted name as it stands in the source, or the node's type for anything else.
func dottedName(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return dottedName(v.X) + "." + v.Sel.Name
	}
	return fmt.Sprintf("%T", e)
}

// mentions reports whether name occurs anywhere in e.
func mentions(e ast.Expr, name string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// The guard above is only worth its name if it refuses what it says it refuses.
// Each row is a body the check must reject, so a check that went blind fails here.
func TestTheNoCopyGuardRefusesWritesAndLeaks(t *testing.T) {
	for name, body := range map[string]string{
		"a write to an entry":            `sec.Data[key] = nil; return "", false, nil`,
		"a delete of an entry":           `delete(sec.Data, key); return "", false, nil`,
		"the entry kept in a variable":   `b := sec.Data[key]; return string(b), true, nil`,
		"the map handed to a function":   `keep(sec.Data); return "", false, nil`,
		"the secret handed on":           `keep(&sec); return "", false, nil`,
		"the entry appended to":          `return string(append(sec.Data[key], 'x')), true, nil`,
		"a read in a goroutine":          `go func() { _ = len(sec.Data[key]) }(); return "", false, nil`,
		"a field other than the entries": `return string(sec.Name), true, nil`,
	} {
		src := "package p\nfunc (s *Server) " + noCopyReader + "(key string) (string, bool, error) {\nvar sec corev1.Secret\n" + body + "\n}\n"
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "case.go", src, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(readsOnly(fset, f.Decls[0].(*ast.FuncDecl))) == 0 {
			t.Errorf("%s: the guard accepted\n%s", name, body)
		}
	}
	// The body the gateway ships must be accepted in the same form, or every row above could be refused for the wrapper.
	ok := "package p\nfunc (s *Server) " + noCopyReader + "(key string) (string, bool, error) {\nvar sec corev1.Secret\n" +
		`if err := s.Client.Get(ctx, name, &sec); err != nil { return "", false, err }; return string(sec.Data[key]), len(sec.Data[key]) > 0, nil` + "\n}\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "ok.go", ok, 0)
	if err != nil {
		t.Fatal(err)
	}
	if bad := readsOnly(fset, f.Decls[0].(*ast.FuncDecl)); len(bad) != 0 {
		t.Errorf("the guard refused a body that only reads: %v", bad)
	}
	if _, err := os.Stat("tenant.go"); err != nil {
		t.Fatalf("the guard reads this directory and tenant.go is not in it: %v", err)
	}
}
