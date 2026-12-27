package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
)

// Every way a request can leave for an engine or its picker, and the one function each may be used in.
//
// A path that sends without asking the grant has to get its transport somewhere, and shows up here as a new user of one of these names.
// Mutations that turn this red: use sharedTransport in a second place, build an http.Client, or take the question out of either door.
func TestEveryWayToAnEngineAsksTheGrant(t *testing.T) {
	want := map[string][]string{
		// The two doors.
		"mayOpen":      {"askPicker", "ask"},
		"ask":          {"RoundTrip", "Read", "askPicker"},
		"stillGranted": {"askPicker", "sendPrompt"},
		// The prompt in a question leaves in one place, which is handed the asking and cannot send without it.
		"ProcessingRequest_RequestBody{}": {"sendPrompt"},
		"sendPrompt":                      {"ask"},
		// What sends, and what each is reached through.
		"transportFor":      {"chatCompletions"},
		"sharedTransport":   {"transportFor"},
		"unpooledTransport": {"transportFor"},
		"plainTransport":    {"sharedTransport", "unpooledTransport"},
		"unpooledPlain":     {"unpooledTransport"},
		"engineTLSUnpooled": {"unpooledTransport", "UseEngineTLS"},
		"Unpooled":          {"UseEngineTLS"},
		"engineTransport":   {"transportFor", "probe"},
		"newTransport":      {"plainTransport", "RetireLeftEndpoints", "engineTransport", "OpenEngineTLS"},
		"engineTLS":         {"sharedTransport", "UseEngineTLS", "newBackendScraper", "probe"},
		// RetireLeftEndpoints puts in place what plainTransport and sharedTransport hand out, and sends nothing itself.
		"transport": {"plainTransport", "RetireLeftEndpoints"},
		"retiring":  {"sharedTransport", "RetireLeftEndpoints"},
		"picked":    {"engineTransport"},
		// The scraper asks for metrics and carries no request.
		"DefaultTransport": {"newTransport", "newBackendScraper"},
		"DefaultClient":    nil,
		"Client{}":         {"newBackendScraper"},
		"Transport{}":      nil,
		// The served revision check has no grant to ask: it is no admitted request, and probe takes nothing from its caller that a client sent.
		// TestAProbeCarriesNothingOfAClient holds it to that.
		"probe":    {"askServed"},
		"PinnedTo": {"probe"},
		// Each hands on to the transport it was built around, and probe sends the one request it makes itself.
		"RoundTrip": {"RoundTrip", "probe"},
		"Do":        {"scrape"},
	}
	got := map[string]map[string]bool{}
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			in := "a declaration of " + f.Name()
			if ok {
				in = fn.Name.Name
			}
			use := func(name string) {
				if _, watched := want[name]; watched {
					if got[name] == nil {
						got[name] = map[string]bool{}
					}
					got[name][in] = true
				}
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					// once.Do and the breaker's own Do take a function and send nothing.
					if n.Sel.Name != "Do" || strings.HasSuffix(exprName(n.X), "client") {
						use(n.Sel.Name)
					}
				case *ast.CallExpr:
					if id, ok := n.Fun.(*ast.Ident); ok {
						use(id.Name)
					}
				case *ast.CompositeLit:
					if sel, ok := n.Type.(*ast.SelectorExpr); ok && (exprName(sel.X) == "http" || exprName(sel.X) == "extprocv3") {
						use(sel.Sel.Name + "{}")
					}
				}
				return true
			})
		}
	}
	for name, users := range want {
		have := slices.Sorted(maps.Keys(got[name]))
		slices.Sort(users)
		if !slices.Equal(have, users) {
			t.Errorf("%s is used in %v, want %v: whatever sends a request asks mayOpen first", name, have, users)
		}
	}
}

// probe asks no grant, so what a client sent must not be able to reach it: it is given a deployment and an address, and makes a request without a body.
// Mutations that turn this red: hand probe the request or a header, or give its request a body.
func TestAProbeCarriesNothingOfAClient(t *testing.T) {
	want := reflect.TypeFor[func(*Server, context.Context, *BackendRef, netip.AddrPort) (*http.Response, error)]()
	if got := reflect.TypeOf((*Server).probe); got != want {
		t.Errorf("probe is %v, want %v", got, want)
	}
	file, err := parser.ParseFile(token.NewFileSet(), "servedrevision.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	made := 0
	ast.Inspect(file, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok && exprName(c.Fun) == "NewRequestWithContext" {
			made++
			if len(c.Args) != 4 || exprName(c.Args[1]) != "MethodGet" || exprName(c.Args[3]) != "nil" {
				t.Error("the probe is not a GET without a body")
			}
		}
		return true
	})
	if made != 1 {
		t.Errorf("the served revision check makes %d requests, want the one in probe", made)
	}
}

// Every read of an InferenceDeployment in this package, by the function it is in.
//
// A function backendRefOf reaches puts what it reads into the snapshot a grant is compared by, so a change of it after admission ends the grant.
// Any other function reads around the snapshot, and has to be named here with what it reads and why that is no request's business.
// Mutations that turn this red: read any field of the deployment in askPicker, in mayOpen or in a new helper of either, and drop a reader from backendRefOf.
func TestADeploymentIsReadOnlyIntoTheSnapshot(t *testing.T) {
	around := map[string][]string{
		// The order of the candidates, by two properties an object keeps for as long as it keeps its UID, which the snapshot has.
		"olderInfD": {"CreationTimestamp", "Name"},
		// The cache's index of the model's name, which the snapshot has as Model.
		"NewCache": {"Spec.Model.Name"},
		// The metric of the mode in force, which serves no request.
		"Collect": {"Name", "Namespace"},
		// What the served revision check reports for the control API to compare, and no request is sent by.
		// Not in the snapshot, because every edit of the spec raises it, a change of the replica count too, and each would end the grants.
		"servedRevisionOf": {"Generation"},
	}
	reads, calls := deploymentReads(t)
	if len(reads["backendAdmission"]) == 0 {
		t.Fatal("found no read where there is one, so this test would pass on anything")
	}
	inSnapshot := map[string]bool{}
	var reach func(string)
	reach = func(fn string) {
		if !inSnapshot[fn] {
			inSnapshot[fn] = true
			for callee := range calls[fn] {
				reach(callee)
			}
		}
	}
	reach("backendRefOf")
	for fn, fields := range reads {
		if have := slices.Sorted(maps.Keys(fields)); !inSnapshot[fn] && !slices.Equal(have, around[fn]) {
			t.Errorf("%s reads %v of an InferenceDeployment outside the snapshot, want %v: read it in backendRefOf and take it from the BackendRef", fn, have, around[fn])
		}
	}
	for fn := range around {
		if len(reads[fn]) == 0 {
			t.Errorf("%s reads nothing any more, and is still allowed to", fn)
		}
	}
}

// deploymentReads type-checks the package and returns the fields each function reads from an InferenceDeployment, and the package's functions each one uses.
// Types and not names decide, so a deployment is known however it is reached.
func deploymentReads(t *testing.T) (reads, calls map[string]map[string]bool) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "go", "list", "-export", "-deps", "-json=ImportPath,Export,GoFiles", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	type listed struct {
		ImportPath, Export string
		GoFiles            []string
	}
	exports := map[string]string{}
	// The package asked for comes last, after everything it needs.
	var self listed
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		self = listed{}
		if err := dec.Decode(&self); err != nil {
			t.Fatal(err)
		}
		exports[self.ImportPath] = self.Export
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range self.GoFiles {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	info := &gotypes.Info{Selections: map[*ast.SelectorExpr]*gotypes.Selection{}, Uses: map[*ast.Ident]gotypes.Object{}}
	conf := gotypes.Config{Importer: importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) { return os.Open(exports[path]) })}
	pkg, err := conf.Check(self.ImportPath, fset, files, info)
	if err != nil {
		t.Fatal(err)
	}
	reads, calls = map[string]map[string]bool{}, map[string]map[string]bool{}
	note := func(in map[string]map[string]bool, fn, what string) {
		if in[fn] == nil {
			in[fn] = map[string]bool{}
		}
		in[fn][what] = true
	}
	for _, f := range files {
		for _, d := range f.Decls {
			in := "a declaration of " + fset.Position(d.Pos()).Filename
			if fn, ok := d.(*ast.FuncDecl); ok {
				in = fn.Name.Name
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.Ident:
					if fn, ok := info.Uses[n].(*gotypes.Func); ok && fn.Pkg() == pkg {
						note(calls, in, fn.Name())
					}
				case *ast.SelectorExpr:
					// The outermost selection is met first and names the whole path; the ones inside it are not looked at again.
					if path, ok := deploymentPath(info, n); ok {
						note(reads, in, path)
						return false
					}
				}
				return true
			})
		}
	}
	return reads, calls
}

// deploymentPath is the path a selection takes from an InferenceDeployment, such as Spec.Model.Name.
func deploymentPath(info *gotypes.Info, sel *ast.SelectorExpr) (string, bool) {
	s := info.Selections[sel]
	if s == nil {
		return "", false
	}
	recv := s.Recv()
	if p, ok := recv.Underlying().(*gotypes.Pointer); ok {
		recv = p.Elem()
	}
	if n, ok := gotypes.Unalias(recv).(*gotypes.Named); ok && n.Obj().Name() == "InferenceDeployment" {
		return sel.Sel.Name, true
	}
	if x, ok := ast.Unparen(sel.X).(*ast.SelectorExpr); ok {
		if path, ok := deploymentPath(info, x); ok {
			if s.Kind() != gotypes.FieldVal {
				return path, true
			}
			return path + "." + sel.Sel.Name, true
		}
	}
	return "", false
}

// The fields are taken from the type, so one added to BackendRef is asked about here without being written down.
// Mutation that turns this red: compare the snapshots field by field and leave one out.
func TestAnyDifferenceFromTheSnapshotEndsTheGrant(t *testing.T) {
	RegisterTestingT(t)
	s := &Server{Client: newRouterClient(newInfD("first", testTenantNS, testModel, 8080, time.Now()), newInfD("second", testTenantNS, testModel, 8080, time.Now()))}
	admitted := func() *grant {
		var refs []*BackendRef
		for _, name := range []string{"first", "second"} {
			ref, err := s.backendNow(t.Context(), &BackendRef{Namespace: testTenantNS, Name: name})
			if err != nil {
				t.Fatal(err)
			}
			refs = append(refs, ref)
		}
		return newGrant(refs, false)
	}
	g := admitted()
	for _, to := range g.may {
		if err := s.mayOpen(t.Context(), g, to); err != nil {
			t.Fatalf("nothing changed, and %s is refused: %v", to.Name, err)
		}
	}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[BackendRef]()) {
		if f.Anonymous || f.Name == "Name" || f.Name == "Namespace" {
			// The two that say which deployment is looked at.
			continue
		}
		g := admitted()
		v := reflect.ValueOf(g.first).Elem().FieldByIndex(f.Index)
		switch v.Kind() {
		case reflect.String:
			v.SetString("another")
		case reflect.Bool:
			v.SetBool(!v.Bool())
		case reflect.Pointer:
			v.Set(reflect.ValueOf(&url.URL{Scheme: schemePlain, Host: "another"}))
		default:
			v.SetInt(v.Int() + 1)
		}
		// Asked for the fallback, whose own snapshot is as it was.
		if err := s.mayOpen(t.Context(), g, g.may[1]); !grantEnded(err) || !g.ended.Load() {
			t.Errorf("%s of the first deployment differs, and the fallback is opened: %v", f.Name, err)
		}
	}
}

// refusingPicker speaks enough HTTP/2 to take each question and refuse its stream as unprocessed, which is what makes gRPC send it again by itself.
// It returns its address and how many prompts arrived.
func refusingPicker(t *testing.T) (netip.AddrPort, *atomic.Int32) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{NextProtos: []string{"h2"}, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	prompts := &atomic.Int32{}
	const (
		data, reset, settings = 0, 3, 4
		ack, refused          = 1, 7
	)
	frame := func(kind, flags byte, stream uint32, payload []byte) []byte {
		b := []byte{0, 0, byte(len(payload)), kind, flags}
		return append(binary.BigEndian.AppendUint32(b, stream), payload...)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				if _, err := io.CopyN(io.Discard, c, int64(len("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"))); err != nil {
					return
				}
				_, _ = c.Write(frame(settings, 0, 0, nil))
				for {
					head := make([]byte, 9)
					if _, err := io.ReadFull(c, head); err != nil {
						return
					}
					payload := make([]byte, int(head[0])<<16|int(head[1])<<8|int(head[2]))
					if _, err := io.ReadFull(c, payload); err != nil {
						return
					}
					switch {
					case head[3] == settings && head[4]&ack == 0:
						_, _ = c.Write(frame(settings, ack, 0, nil))
					case head[3] == data && bytes.Contains(payload, []byte("PROMPT")):
						prompts.Add(1)
						_, _ = c.Write(frame(reset, 0, binary.BigEndian.Uint32(head[5:]), binary.BigEndian.AppendUint32(nil, refused)))
					}
				}
			}()
		}
	}()
	return netip.MustParseAddrPort(ln.Addr().String()), prompts
}

// Mutation that turns this red: let gRPC keep what was sent, so that it can send it again.
func TestNoPromptIsSentToAPickerMoreOftenThanWasAsked(t *testing.T) {
	addr, prompts := refusingPicker(t)
	budget, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var c endpointPickers
	var asked atomic.Int32
	_, err := c.ask(t.Context(), budget, addr, "chat-epp.a.svc", "chat-epp", httptest.NewRequest(http.MethodPost, "/", nil), []byte("PROMPT"),
		func() error { asked.Add(1); return nil })
	if err == nil {
		t.Fatal("a picker that refuses every stream answered")
	}
	if prompts.Load() != 1 || asked.Load() != 1 {
		t.Errorf("the prompt was sent %d times for %d askings: %v", prompts.Load(), asked.Load(), err)
	}
}

// exprName is the last name of a plain expression, such as client of b.client.
func exprName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

// The count is the one field that is not compared as it is, so every reader of it must ask no more than whether there are several.
func TestScalingEndsNoGrantUnlessOneEngineBecomesSeveral(t *testing.T) {
	for _, c := range []struct {
		was, is int32
		same    bool
	}{{2, 5, true}, {5, 2, true}, {1, 2, false}, {2, 1, false}, {1, 1, true}} {
		if got := oneOrMore(BackendRef{Engines: c.was}) == oneOrMore(BackendRef{Engines: c.is}); got != c.same {
			t.Errorf("from %d to %d engines: same = %v, want %v", c.was, c.is, got, c.same)
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if strings.Contains(line, ".Engines") && !strings.Contains(line, ".Engines > 1") && !strings.Contains(line, "b.Engines = min(") {
				t.Errorf("%s:%d reads the engine count for more than whether there are several: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}
