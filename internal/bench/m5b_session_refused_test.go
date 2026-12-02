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

package bench

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestM5bSessionRefusesBeforeTouchingTheCluster runs the refused session with aws and kubectl replaced by recorders.
//
// The static checks on this script read its text, and the code after an unconditional exit still satisfies them.
// What matters is that the refusal fires before anything reaches AWS or the cluster: the EXIT trap's cleanup scales
// GPU node groups down, so a refusal after it is armed could stop a group this run never touched.
// Mutation that turns this red: move the refusal below the trap, or delete it.
func TestM5bSessionRefusesBeforeTouchingTheCluster(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	// Created empty up front, so a recorder that cannot write is a read error below rather than an empty log.
	if err := os.WriteFile(calls, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"aws", "kubectl", "eksctl", "docker"} {
		// Single-quoted, so a temporary directory with a space still names the log.
		body := "#!/bin/sh\necho " + tool + " \"$@\" >> '" + strings.ReplaceAll(calls, "'", `'\''`) + "'\nexit 0\n"
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "../../hack/m5b-gpu-session.sh")
	// KCTX is left unset, so a refusal moved below the default context lookup reaches the kubectl recorder.
	env := []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PATH=") && !strings.HasPrefix(kv, "KCTX=") {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the session ran to the end; it must refuse:\n%s", out)
	}
	if !strings.Contains(string(out), "#703") {
		t.Errorf("the session failed for another reason than the #703 refusal:\n%s", out)
	}
	b, rerr := os.ReadFile(calls)
	if rerr != nil {
		t.Fatalf("read the recorder log: %v", rerr)
	}
	if len(b) > 0 {
		t.Errorf("the session reached the cluster or AWS before refusing:\n%s", b)
	}
}
