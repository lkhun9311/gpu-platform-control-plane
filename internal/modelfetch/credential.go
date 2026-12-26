package modelfetch

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// credential signs requests; token is set only for a temporary one.
type credential struct{ key, secret, token string }

// credentials takes the keys of a store user, or trades the Pod's token for a role's temporary ones.
// There is no third source, and holding both is an error, because which of them reads the model must not be a guess.
func credentials(ctx context.Context, r Request) (credential, error) {
	c := credential{r.Getenv("AWS_ACCESS_KEY_ID"), r.Getenv("AWS_SECRET_ACCESS_KEY"), r.Getenv("AWS_SESSION_TOKEN")}
	role := r.Getenv("AWS_ROLE_ARN")
	switch {
	case role != "" && (c.key != "" || c.secret != ""):
		return credential{}, errors.New("the model reader's Secret holds both keys and AWS_ROLE_ARN; keep one")
	case role != "":
		return assumeRole(ctx, r, role)
	case c.key == "" || c.secret == "":
		return credential{}, errors.New("the model reader's Secret holds neither AWS_ACCESS_KEY_ID with AWS_SECRET_ACCESS_KEY nor AWS_ROLE_ARN")
	}
	return c, nil
}

func assumeRole(ctx context.Context, r Request, role string) (credential, error) {
	token, err := os.ReadFile(r.Getenv(TokenFileVar))
	if err != nil {
		return credential{}, fmt.Errorf("read the Pod's token: %w", err)
	}
	endpoint := r.Getenv("AWS_ENDPOINT_URL_STS")
	if endpoint == "" {
		// The regional service, because the global one is not served in every partition.
		endpoint = "https://sts." + r.Getenv("AWS_REGION") + ".amazonaws.com"
	}
	form := url.Values{"Action": {"AssumeRoleWithWebIdentity"}, "Version": {"2011-06-15"}, "RoleArn": {role},
		"RoleSessionName": {"model-fetch"}, "WebIdentityToken": {strings.TrimSpace(string(token))}}
	// In the body and not the address, so the token is in no access log.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return credential{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := r.Client.Do(req)
	if err != nil {
		return credential{}, fmt.Errorf("ask the token service for the reader's role: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := xml.NewDecoder(io.LimitReader(resp.Body, maxErrorBody))
	if resp.StatusCode != http.StatusOK {
		var refusal struct {
			Code string `xml:"Error>Code"`
		}
		_ = body.Decode(&refusal)
		// The role's name holds the account's number, and this text ends on an object the tenant reads.
		return credential{}, answered("the token service", "the model reader's role", resp.StatusCode, refusal.Code)
	}
	var got struct {
		Key    string `xml:"AssumeRoleWithWebIdentityResult>Credentials>AccessKeyId"`
		Secret string `xml:"AssumeRoleWithWebIdentityResult>Credentials>SecretAccessKey"`
		Token  string `xml:"AssumeRoleWithWebIdentityResult>Credentials>SessionToken"`
	}
	if err := body.Decode(&got); err != nil {
		return credential{}, fmt.Errorf("read the token service's answer: %w", err)
	}
	if got.Key == "" || got.Secret == "" || got.Token == "" {
		return credential{}, errors.New("the token service's answer holds no credential")
	}
	return credential{got.Key, got.Secret, got.Token}, nil
}

// sign puts AWS Signature Version 4 on a request without a body or a query.
func sign(req *http.Request, c credential, region, service string, now time.Time) {
	empty := sha256.Sum256(nil)
	body, stamp, day := hex.EncodeToString(empty[:]), now.Format("20060102T150405Z"), now.Format("20060102")
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", body)
	if c.token != "" {
		req.Header.Set("X-Amz-Security-Token", c.token)
	}
	headers := map[string]string{"host": req.URL.Host}
	for name := range req.Header {
		headers[strings.ToLower(name)] = req.Header.Get(name)
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)
	var canonical strings.Builder
	canonical.WriteString(req.Method + "\n" + req.URL.EscapedPath() + "\n\n")
	for _, name := range names {
		canonical.WriteString(name + ":" + strings.TrimSpace(headers[name]) + "\n")
	}
	signed := strings.Join(names, ";")
	canonical.WriteString("\n" + signed + "\n" + body)
	sum := sha256.Sum256([]byte(canonical.String()))
	scope := day + "/" + region + "/" + service + "/aws4_request"
	mac := []byte("AWS4" + c.secret)
	for _, part := range []string{day, region, service, "aws4_request", "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(sum[:])} {
		m := hmac.New(sha256.New, mac)
		m.Write([]byte(part))
		mac = m.Sum(nil)
	}
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.key+"/"+scope+",SignedHeaders="+signed+",Signature="+hex.EncodeToString(mac))
}

// escape encodes a path as the signature expects it: every byte but the unreserved ones and the slash.
// net/url leaves more bytes as they are, and a name with one of them would be refused for its signature.
func escape(p string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~/"
	var b strings.Builder
	for i := range len(p) {
		if strings.IndexByte(unreserved, p[i]) >= 0 {
			b.WriteByte(p[i])
		} else {
			fmt.Fprintf(&b, "%%%02X", p[i])
		}
	}
	return b.String()
}
