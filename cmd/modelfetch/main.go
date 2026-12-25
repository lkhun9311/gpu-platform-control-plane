// Command modelfetch is the init container that downloads a tenant's model before its engine starts.
//
// The operator renders it for an InferenceDeployment with spec.model.manifestSHA256, and docs/22_MODEL_ARTIFACT_ACCESS.md describes it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/modelfetch"
)

// terminationLog is where the kubelet reads a container's last words, which the operator puts on the InferenceDeployment.
const terminationLog = "/dev/termination-log"

func main() {
	var r modelfetch.Request
	flag.StringVar(&r.URI, "uri", "", "the model's address, s3://<bucket>/<path>")
	flag.StringVar(&r.ManifestSHA256, "manifest-sha256", "", "the SHA-256 of the object "+modelfetch.ManifestName+" under it")
	flag.StringVar(&r.Dir, "dir", "", "the directory to write the model to")
	flag.Parse()
	// The first process of a container ignores a TERM nobody handles, and a deleted Pod would wait out its grace period.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	got, err := modelfetch.Fetch(ctx, r)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "model-fetch:", err)
		// Without a container there is no such file, and the line above has said it.
		_ = os.WriteFile(terminationLog, []byte(err.Error()), 0o600)
		if refused := new(modelfetch.RefusedError); errors.As(err, &refused) {
			os.Exit(modelfetch.ExitRefused)
		}
		os.Exit(1)
	}
	line, _ := json.Marshal(struct {
		URI            string `json:"uri"`
		ManifestSHA256 string `json:"manifestSHA256"`
		modelfetch.Result
	}{r.URI, r.ManifestSHA256, got})
	fmt.Println(string(line))
}
