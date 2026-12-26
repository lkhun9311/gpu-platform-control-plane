package modelfetch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// The example AWS publishes for a GET of an object, "Signature Calculations for the Authorization Header" in the S3 API reference.
// Mutations that turn this red: any change to the canonical request, the scope or the key's derivation.
func TestSignatureIsTheOneAWSPublishes(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-9")
	sign(req, credential{key: "AKIAIOSFODNN7EXAMPLE", secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}, "us-east-1", "s3", time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	if got, want := req.Header.Get("Authorization"), "Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"; !strings.HasSuffix(got, want) {
		t.Fatalf("%s, want it to end in %s", got, want)
	}
}

// fakeStore answers for the bucket models, and refuses whatever is asked without the key it expects.
type fakeStore struct {
	objects map[string]string
	key     string
	asked   []string
	tokens  []string
}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/models/")
	f.asked = append(f.asked, r.URL.EscapedPath())
	f.tokens = append(f.tokens, r.Header.Get("X-Amz-Security-Token"))
	fail := func(status int, code string) {
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><Error><Code>%s</Code><RequestId>%d</RequestId></Error>`, code, len(f.asked))
	}
	switch body, ok := f.objects[name]; {
	case !strings.Contains(r.Header.Get("Authorization"), "Credential="+f.key+"/"):
		fail(http.StatusForbidden, "AccessDenied")
	case !ok:
		fail(http.StatusNotFound, "NoSuchKey")
	default:
		_, _ = w.Write([]byte(body))
	}
}

const weights = "the weights"

func newStore() (*fakeStore, string) {
	manifest := digest("{}") + "  config.json\n" + digest(weights) + " *shards/a b+1.bin\n"
	return &fakeStore{key: "reader-a", objects: map[string]string{
		"a/chat/" + ManifestName: manifest, "a/chat/config.json": "{}", "a/chat/shards/a b+1.bin": weights, "a/chat/not-listed": "x",
	}}, digest(manifest)
}

func env(vars map[string]string) func(string) string { return func(k string) string { return vars[k] } }

func keys(url string) map[string]string {
	return map[string]string{"AWS_ACCESS_KEY_ID": "reader-a", "AWS_SECRET_ACCESS_KEY": "s", "AWS_REGION": "us-east-1", "AWS_ENDPOINT_URL_S3": url}
}

func TestADownloadIsTheFilesTheManifestLists(t *testing.T) {
	f, pin := newStore()
	srv := httptest.NewServer(f)
	defer srv.Close()
	dir := t.TempDir()
	// What an earlier try left half written is replaced.
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("half of a longer file"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Fetch(t.Context(), Request{URI: "s3://models/a/chat", ManifestSHA256: pin, Dir: dir, Getenv: env(keys(srv.URL))})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Result{Files: 2, Bytes: int64(2 + len(weights))}); got != want {
		t.Errorf("result %+v, want %+v", got, want)
	}
	for name, want := range map[string]string{"config.json": "{}", "shards/a b+1.bin": weights} {
		if raw, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(raw) != want {
			t.Errorf("%s holds %q (%v), want %q", name, raw, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "not-listed")); !os.IsNotExist(err) {
		t.Errorf("a file the manifest does not list was downloaded (%v)", err)
	}
	// The signature covers the path as it is sent, so a plus sign and a space have to be encoded the store's way.
	if last := f.asked[len(f.asked)-1]; last != "/models/a/chat/shards/a%20b%2B1.bin" {
		t.Errorf("asked for %s", last)
	}
}

// Mutations that turn this red: skip either digest, and drop the check of a name.
func TestWhatIsNotTheReviewedModelDoesNotArrive(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(objects map[string]string)
		repin  bool
		want   string
	}{
		"the manifest was replaced":    {func(o map[string]string) { o["a/chat/"+ManifestName] += digest("x") + "  not-listed\n" }, false, "spec.model.manifestSHA256"},
		"a file was replaced":          {func(o map[string]string) { o["a/chat/config.json"] = "{ }" }, false, "config.json has SHA-256"},
		"a file is missing":            {func(o map[string]string) { delete(o, "a/chat/config.json") }, false, "404 NoSuchKey"},
		"a name leaves the directory":  {func(o map[string]string) { o["a/chat/"+ManifestName] = digest("{}") + "  ../../b/chat/config.json\n" }, true, "leaves the model's directory"},
		"a name is absolute":           {func(o map[string]string) { o["a/chat/"+ManifestName] = digest("{}") + "  /etc/passwd\n" }, true, "leaves the model's directory"},
		"a name is listed twice":       {func(o map[string]string) { o["a/chat/"+ManifestName] += digest("{}") + "  config.json\n" }, true, "listed twice"},
		"the manifest is empty":        {func(o map[string]string) { o["a/chat/"+ManifestName] = "" }, true, "lists no file"},
		"the manifest is another file": {func(o map[string]string) { o["a/chat/"+ManifestName] = "<html>\n" }, true, "not one of sha256sum's"},
		"the manifest has no end":      {func(o map[string]string) { o["a/chat/"+ManifestName] = strings.Repeat("a", maxManifest+2) }, true, "larger than"},
	} {
		t.Run(name, func(t *testing.T) {
			f, pin := newStore()
			tc.change(f.objects)
			if tc.repin {
				pin = digest(f.objects["a/chat/"+ManifestName])
			}
			srv := httptest.NewServer(f)
			defer srv.Close()
			_, err := Fetch(t.Context(), Request{URI: "s3://models/a/chat", ManifestSHA256: pin, Dir: t.TempDir(), Getenv: env(keys(srv.URL))})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if refused := new(RefusedError); errors.As(err, &refused) {
				t.Errorf("%v is reported as a refusal of the store", err)
			}
		})
	}
}

// The operator puts the text on the object, so it repeats word for word and names no identity.
func TestARefusalIsTheStoresOwn(t *testing.T) {
	f, pin := newStore()
	f.key = "reader-b"
	srv := httptest.NewServer(f)
	defer srv.Close()
	for range 2 {
		_, err := Fetch(t.Context(), Request{URI: "s3://models/a/chat", ManifestSHA256: pin, Dir: t.TempDir(), Getenv: env(keys(srv.URL))})
		refused := new(RefusedError)
		if !errors.As(err, &refused) || refused.Status != http.StatusForbidden || refused.Code != "AccessDenied" {
			t.Fatalf("error %v, want the store's 403 AccessDenied", err)
		}
		if want := "the store answered 403 AccessDenied for s3://models/a/chat/" + ManifestName; err.Error() != want {
			t.Errorf("%q, want %q", err, want)
		}
	}
}

// Mutations that turn this red: send a request without a credential, take one of two, and look for a third.
func TestOnlyTheReadersCredentialIsUsed(t *testing.T) {
	f, pin := newStore()
	f.key = "TEMPKEY"
	srv := httptest.NewServer(f)
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("pod-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deny := false
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if deny || r.Method != http.MethodPost || r.URL.RawQuery != "" || r.PostForm.Get("Action") != "AssumeRoleWithWebIdentity" ||
			r.PostForm.Get("WebIdentityToken") != "pod-token" || r.PostForm.Get("RoleArn") != "role-of-a" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<ErrorResponse><Error><Code>AccessDenied</Code></Error></ErrorResponse>`))
			return
		}
		_, _ = w.Write([]byte(`<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleWithWebIdentityResult><Credentials>` +
			`<AccessKeyId>TEMPKEY</AccessKeyId><SecretAccessKey>temp</SecretAccessKey><SessionToken>session</SessionToken></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`))
	}))
	defer sts.Close()
	role := map[string]string{"AWS_ROLE_ARN": "role-of-a", TokenFileVar: token, "AWS_REGION": "us-east-1", "AWS_ENDPOINT_URL_S3": srv.URL, "AWS_ENDPOINT_URL_STS": sts.URL}
	fetch := func(vars map[string]string) error {
		_, err := Fetch(t.Context(), Request{URI: "s3://models/a/chat", ManifestSHA256: pin, Dir: t.TempDir(), Getenv: env(vars)})
		return err
	}
	if err := fetch(role); err != nil {
		t.Fatal(err)
	}
	for _, got := range f.tokens {
		if got != "session" {
			t.Errorf("a request carried the session token %q", got)
		}
	}
	deny = true
	if err, refused := fetch(role), new(RefusedError); !errors.As(err, &refused) || strings.Contains(err.Error(), "role-of-a") {
		t.Errorf("error %v, want a refusal that does not name the role", err)
	}

	before := len(f.asked)
	both := keys(srv.URL)
	both["AWS_ROLE_ARN"] = "role-of-a"
	none := map[string]string{"AWS_REGION": "us-east-1", "AWS_ENDPOINT_URL_S3": srv.URL, TokenFileVar: token}
	for name, vars := range map[string]map[string]string{"both": both, "none": none} {
		if err := fetch(vars); err == nil || !strings.Contains(err.Error(), "Secret holds") {
			t.Errorf("%s: error %v", name, err)
		}
	}
	if len(f.asked) != before {
		t.Error("the store was asked without the reader's credential")
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	f, pin := newStore()
	to := httptest.NewServer(f)
	defer to.Close()
	from := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, to.URL+r.URL.Path, http.StatusMovedPermanently)
	}))
	defer from.Close()
	_, err := Fetch(t.Context(), Request{URI: "s3://models/a/chat", ManifestSHA256: pin, Dir: t.TempDir(), Getenv: env(keys(from.URL))})
	if err == nil || !strings.Contains(err.Error(), "answered 301") || len(f.asked) != 0 {
		t.Fatalf("error %v after %d requests to the other address, want the 301 itself", err, len(f.asked))
	}
}
