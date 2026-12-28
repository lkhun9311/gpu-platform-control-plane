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

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAnIdleConnectionIsClosed(t *testing.T) {
	// Without it Go falls back to ReadTimeout, which is not set either, and an idle client keeps its connection for ever.
	if got := newServer("127.0.0.1:0", nil).IdleTimeout; got <= 0 || got > 5*time.Minute {
		t.Errorf("an idle connection is kept for %s", got)
	}
}

func TestSetupNamesWhatIsMissing(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("index.html", "page")
	secret, empty := write("secret", "made-for-this-test\n"), write("empty", "\n")
	page := "--files=" + dir
	google := []string{
		page, "--sign-in=google", "--public-url=https://console.example.com",
		"--control-api-url=https://control-api.example.com",
	}
	withClient := append(slices.Clip(google), "--google-client-id=id")
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"disabled by default":    {[]string{page}, ""},
		"google":                 {append(slices.Clip(withClient), "--google-client-secret-file="+secret), ""},
		"no secret file":         {withClient, "--google-client-secret-file"},
		"an empty secret file":   {append(slices.Clip(withClient), "--google-client-secret-file="+empty), "is empty"},
		"no client ID":           {append(slices.Clip(google), "--google-client-secret-file="+secret), "client ID"},
		"a gateway without keys": {append(slices.Clip(withClient), "--google-client-secret-file="+secret, "--gateway-url=https://gateway.example.com"), "keys"},
		"a gateway in plaintext": {append(slices.Clip(withClient), "--google-client-secret-file="+secret, "--gateway-keys-dir="+dir,
			"--gateway-url=http://gateway.example.com"), "must be https"},
		"a gateway in plaintext, allowed": {append(slices.Clip(withClient), "--google-client-secret-file="+secret, "--gateway-keys-dir="+dir,
			"--gateway-url=http://gateway.example.com", "--gateway-plaintext"), ""},
		"a log store and billing": {append(slices.Clip(withClient), "--google-client-secret-file="+secret, "--logs-url=https://logs.example.com",
			"--logs-credentials-file="+secret, "--billing-url=http://127.0.0.1:8085", "--billing-credentials-file="+secret), ""},
		"a log store in plaintext": {append(slices.Clip(withClient), "--google-client-secret-file="+secret, "--logs-url=http://logs.example.com",
			"--logs-credentials-file="+secret), "log store's URL must be https"},
		"billing in plaintext": {append(slices.Clip(withClient), "--google-client-secret-file="+secret, "--billing-url=http://billing.example.com",
			"--billing-credentials-file="+secret), "billing service's URL must be https"},
		"a log store in plaintext, allowed": {append(slices.Clip(withClient), "--google-client-secret-file="+secret, "--logs-url=http://logs.example.com",
			"--logs-credentials-file="+secret, "--evidence-plaintext"), ""},
		"an empty log store credential": {[]string{page, "--logs-credentials-file=" + empty}, "--logs-credentials-file"},
		"an empty billing credential":   {[]string{page, "--billing-credentials-file=" + empty}, "--billing-credentials-file"},
		"another word for sign-in":      {[]string{page, "--sign-in=on"}, "google or disabled"},
		"no built page":                 {[]string{"--files=" + dir + "/none"}, "no built page"},
		"a CA file without a CA":        {[]string{page, "--control-api-ca-file=" + empty}, "no certificate"},
	} {
		_, handler, err := setup(tc.args)
		switch {
		case tc.want == "" && (err != nil || handler == nil):
			t.Errorf("%s: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: got %v, want an error naming %q", name, err, tc.want)
		}
	}
}
