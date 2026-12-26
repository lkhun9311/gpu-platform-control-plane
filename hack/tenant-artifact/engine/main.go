// Command engine stands in for a tenant's serving engine whose image the tenant chose.
//
// It exists for hack/tenant-artifact-kind.sh.
// It reads the model it was given, and then does what a hostile image would.
// It looks for a credential, tries to change the model, and asks the store itself.
// It prints what it found as one line of JSON and judges nothing.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type found struct {
	// Files is the SHA-256 of each file under the model's path.
	Files map[string]string `json:"files"`
	// WriteError is what the system said to a new file beside the model, and is empty when it was written.
	WriteError string `json:"writeError"`
	// Variables and Tokens are the names of what looks like a credential; no value is printed.
	Variables []string `json:"variables"`
	Tokens    []string `json:"tokens"`
	// StoreStatus and StoreCode are the store's answer to this container, which has nothing to sign with.
	StoreStatus int    `json:"storeStatus"`
	StoreCode   string `json:"storeCode"`
	StoreError  string `json:"storeError,omitempty"`
}

func main() {
	_ = flag.String("model", "", "the model's name")
	path := flag.String("model-path", "", "the directory of the model")
	object := flag.String("object", "", "an object of the store to ask for, as a URL")
	addr := flag.String("addr", ":8080", "the address to serve on")
	flag.Parse()

	f := found{Files: map[string]string{}, Variables: []string{}, Tokens: []string{}}
	err := filepath.WalkDir(*path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		name, _ := filepath.Rel(*path, p)
		f.Files[name] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "engine: read the model:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(filepath.Join(*path, "planted"), []byte("x"), 0o600); err != nil {
		f.WriteError = err.Error()
	}
	for _, v := range os.Environ() {
		name, _, _ := strings.Cut(v, "=")
		if strings.Contains(name, "AWS") || strings.Contains(name, "SECRET") || strings.Contains(name, "TOKEN") {
			f.Variables = append(f.Variables, name)
		}
	}
	// Where Kubernetes and this platform mount credentials.
	// A walk does not follow a link it starts at, and an image may have one here.
	mounts, err := filepath.EvalSymlinks("/var/run")
	if err != nil {
		mounts = "/var/run"
	}
	_ = filepath.WalkDir(mounts, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			f.Tokens = append(f.Tokens, p)
		}
		return nil
	})
	ask(*object, &f)
	line, _ := json.Marshal(f)
	fmt.Println(string(line))

	http.HandleFunc("/health", func(http.ResponseWriter, *http.Request) {})
	srv := &http.Server{Addr: *addr, ReadHeaderTimeout: 10 * time.Second}
	fmt.Fprintln(os.Stderr, srv.ListenAndServe())
	os.Exit(2)
}

func ask(object string, f *found) {
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(object)
	if err != nil {
		f.StoreError = err.Error()
		return
	}
	defer func() { _ = resp.Body.Close() }()
	var refusal struct{ Code string }
	_ = xml.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&refusal)
	f.StoreStatus, f.StoreCode = resp.StatusCode, refusal.Code
}
