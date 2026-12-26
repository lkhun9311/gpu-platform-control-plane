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
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
		"transportFor":    {"chatCompletions"},
		"sharedTransport": {"transportFor"},
		"engineTransport": {"transportFor"},
		"newTransport":    {"sharedTransport", "engineTransport", "OpenEngineTLS"},
		"engineTLS":       {"sharedTransport", "UseEngineTLS", "newBackendScraper"},
		"transport":       {"sharedTransport"},
		"picked":          {"engineTransport"},
		// The scraper asks for metrics and carries no request.
		"DefaultTransport": {"newTransport", "newBackendScraper"},
		"DefaultClient":    nil,
		"Client{}":         {"newBackendScraper"},
		"Transport{}":      nil,
		// Each hands on to the transport it was built around.
		"RoundTrip": {"RoundTrip"},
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
