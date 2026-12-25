// Package modelfetch downloads one model from an object store with one tenant's credential, and checks every byte of it.
//
// It runs in an init container of the platform's image, so the engine's image, which the tenant chooses, never holds the credential.
//
// The AWS SDK is not used on purpose.
// Its default chain ends at the node's own role, and a download that fell back to it would read whatever the node may read.
// This package knows the two credentials the Secret can hold and no other.
package modelfetch

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// ManifestName is the object under the model's address that lists its files, in the format sha256sum writes.
	ManifestName = "SHA256SUMS"

	// TokenFileVar names the projected ServiceAccount token, as the AWS SDKs do.
	TokenFileVar = "AWS_WEB_IDENTITY_TOKEN_FILE"

	// ExitRefused is the exit code for a download the store or the token service refused, apart from every other failure.
	ExitRefused = 3

	// maxManifest bounds the one object that is read into memory.
	maxManifest = 1 << 20
	// maxErrorBody bounds how much of an error answer is read for its code.
	maxErrorBody = 64 << 10
)

// RefusedError is a store or a token service that knew what was asked and said no.
type RefusedError struct {
	// Who answered, and What was asked for.
	Who, What string
	Status    int
	// Code is the service's own error code.
	Code string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("%s answered %d %s for %s", e.Who, e.Status, e.Code, e.What)
}

// Request is one download.
type Request struct {
	// URI is s3://<bucket>/<path>, a directory that holds ManifestName.
	URI string
	// ManifestSHA256 is the hex SHA-256 of that object.
	ManifestSHA256 string
	// Dir exists and receives the files.
	Dir string
	// Getenv reads the credential and the addresses; nil is os.Getenv.
	Getenv func(string) string
	// Client sends the requests; nil is NewClient's.
	Client *http.Client
	// Now is the signing clock; nil is the wall clock.
	Now func() time.Time
}

// Result is what arrived.
type Result struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

// NewClient returns a client that follows no redirect: a redirected request would carry a signature for another address, and a wrong region has to be seen.
func NewClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	// Otherwise the transport would unpack an object stored as gzip, and its digest would be another one's.
	t.DisableCompression = true
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Fetch downloads the manifest, holds it to the digest, and then downloads each file it lists and holds that to its own.
func Fetch(ctx context.Context, r Request) (Result, error) {
	if r.Getenv == nil {
		r.Getenv = os.Getenv
	}
	if r.Client == nil {
		r.Client = NewClient()
	}
	if r.Now == nil {
		r.Now = time.Now
	}
	bucket, prefix, err := parseURI(r.URI)
	if err != nil {
		return Result{}, err
	}
	cred, err := credentials(ctx, r)
	if err != nil {
		return Result{}, err
	}
	s := store{r: r, cred: cred, bucket: bucket, region: r.Getenv("AWS_REGION"), endpoint: strings.TrimSuffix(r.Getenv("AWS_ENDPOINT_URL_S3"), "/")}
	if s.region == "" {
		return Result{}, errors.New("AWS_REGION is not set in the model reader's Secret")
	}
	if s.endpoint == "" {
		s.endpoint = "https://s3." + s.region + ".amazonaws.com"
	}

	var manifest bytes.Buffer
	sum, _, err := s.get(ctx, prefix+"/"+ManifestName, &manifest, maxManifest)
	if err != nil {
		return Result{}, err
	}
	if sum != r.ManifestSHA256 {
		return Result{}, fmt.Errorf("%s/%s has SHA-256 %s and spec.model.manifestSHA256 is %s", r.URI, ManifestName, sum, r.ManifestSHA256)
	}
	files, err := parseManifest(manifest.Bytes())
	if err != nil {
		return Result{}, fmt.Errorf("%s/%s: %w", r.URI, ManifestName, err)
	}
	// A root refuses any name that would leave the directory, a link among them, whatever the manifest says.
	root, err := os.OpenRoot(r.Dir)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = root.Close() }()
	var res Result
	for _, f := range files {
		n, err := s.save(ctx, root, prefix, f)
		if err != nil {
			return Result{}, err
		}
		res.Files++
		res.Bytes += n
	}
	return res, nil
}

var addressForm = regexp.MustCompile(`^s3://([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])((?:/[A-Za-z0-9_-][A-Za-z0-9._=-]*)+)$`)

// parseURI takes the form the CRD admits and nothing wider, so a drift between the two refuses rather than guesses.
func parseURI(uri string) (bucket, prefix string, err error) {
	m := addressForm.FindStringSubmatch(uri)
	if m == nil {
		return "", "", fmt.Errorf("%q is not of the form s3://<bucket>/<path>", uri)
	}
	return m[1], strings.TrimPrefix(m[2], "/"), nil
}

type file struct{ sum, name string }

var hexSum = regexp.MustCompile(`^[0-9a-f]{64}$`)

func parseManifest(raw []byte) ([]file, error) {
	var files []file
	seen := map[string]bool{}
	lines := bufio.NewScanner(bytes.NewReader(raw))
	for lines.Scan() {
		// Two spaces, or a space and a star for a file read as binary.
		sum, name, ok := strings.Cut(lines.Text(), " ")
		if ok && (strings.HasPrefix(name, " ") || strings.HasPrefix(name, "*")) {
			name = name[1:]
		} else {
			ok = false
		}
		if !ok || !hexSum.MatchString(sum) {
			return nil, fmt.Errorf("line %q is not one of sha256sum's", lines.Text())
		}
		name = strings.TrimPrefix(name, "./")
		if !filepath.IsLocal(name) || path.Clean(name) != name || name == "." {
			return nil, fmt.Errorf("the name %q leaves the model's directory or is not in its shortest form", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("%q is listed twice", name)
		}
		seen[name] = true
		files = append(files, file{sum, name})
	}
	if err := lines.Err(); err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("it lists no file")
	}
	return files, nil
}

type store struct {
	r                        Request
	cred                     credential
	bucket, region, endpoint string
}

// save writes one file of the model and holds it to its digest.
func (s store) save(ctx context.Context, root *os.Root, prefix string, f file) (int64, error) {
	// The engine runs as another user, so what it reads is readable to all; nothing else mounts the volume.
	if dir := path.Dir(f.name); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return 0, err
		}
	}
	out, err := root.OpenFile(f.name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	sum, n, err := s.get(ctx, prefix+"/"+f.name, out, -1)
	// A full disk can show only when the file is closed.
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, err
	}
	if sum != f.sum {
		return 0, fmt.Errorf("%s/%s has SHA-256 %s and %s lists %s", s.r.URI, f.name, sum, ManifestName, f.sum)
	}
	return n, nil
}

// get streams one object and returns its SHA-256; a limit below zero is none.
func (s store) get(ctx context.Context, key string, to io.Writer, limit int64) (string, int64, error) {
	what := "s3://" + s.bucket + "/" + key
	base, err := url.Parse(s.endpoint)
	if err != nil {
		return "", 0, fmt.Errorf("the store's address: %w", err)
	}
	// The path style works for a store inside the cluster and for S3, and keeps the bucket out of the host's name.
	base.Path, base.RawPath = "/"+s.bucket+"/"+key, escape("/"+s.bucket+"/"+key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return "", 0, err
	}
	sign(req, s.cred, s.region, "s3", s.r.Now().UTC())
	resp, err := s.r.Client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("ask the store for %s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		var body struct{ Code string }
		_ = xml.NewDecoder(io.LimitReader(resp.Body, maxErrorBody)).Decode(&body)
		return "", 0, answered("the store", what, resp.StatusCode, body.Code)
	}
	h, src := sha256.New(), io.Reader(resp.Body)
	if limit >= 0 {
		src = io.LimitReader(src, limit+1)
	}
	n, err := io.Copy(io.MultiWriter(to, h), src)
	if err != nil {
		return "", 0, fmt.Errorf("download %s: %w", what, err)
	}
	if limit >= 0 && n > limit {
		return "", 0, fmt.Errorf("%s is larger than %d bytes", what, limit)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

var errorCode = regexp.MustCompile(`^[A-Za-z0-9.]{1,64}$`)

// answered is the error for an answer that is not the object.
// Its text has nothing that changes from one try to the next, so a status that repeats it is written once.
func answered(who, what string, status int, code string) error {
	if !errorCode.MatchString(code) {
		code = "without an error code"
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return &RefusedError{Who: who, What: what, Status: status, Code: code}
	}
	return fmt.Errorf("%s answered %d %s for %s", who, status, code, what)
}
