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
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// redisFlags is a valid redis store configuration whose address nothing needs to answer, because building the store contacts nobody.
func redisFlags() rateLimitFlags {
	return rateLimitFlags{
		store: rateLimitStoreRedis,
		redis: gateway.RedisRateLimitConfig{
			Addr:          "127.0.0.1:1",
			KeyPrefix:     gateway.DefaultRedisKeyPrefix,
			Timeout:       gateway.DefaultRedisTimeout,
			FailurePolicy: gateway.RedisFailureLocal,
		},
	}
}

// The default store is the one the gateway always had, so a gateway started with no new flag is unchanged.
func TestInstallRateLimiterMemoryIsTheDefault(t *testing.T) {
	var f rateLimitFlags
	f.store = rateLimitStoreMemory
	closeFn, err := installRateLimiter(&gateway.Server{}, f, gateway.AdmissionSerialPrefill)
	if err != nil {
		t.Fatalf("the memory store refused serial-prefill, which it has always run: %v", err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("closing the memory store failed: %v", err)
	}
}

// Every holding mode keeps per-process state, so the shared store must refuse each one before anything is built.
// Mutation that turns this red: let CheckSharedStoreAdmission accept every mode.
func TestInstallRateLimiterRedisRefusesPerProcessAdmission(t *testing.T) {
	for _, mode := range []gateway.AdmissionMode{
		gateway.AdmissionStaticCap, gateway.AdmissionProspective,
		gateway.AdmissionSerialPrefill, gateway.AdmissionFixedSpacing, gateway.AdmissionKVAware,
	} {
		if _, err := installRateLimiter(&gateway.Server{}, redisFlags(), mode); err == nil {
			t.Errorf("the redis store started with --admission-mode=%s, whose state each replica would keep on its own", mode)
		}
	}
	// The control: off, the one supported multi-replica mode, still starts, so the check is not a blanket refusal.
	closeFn, err := installRateLimiter(&gateway.Server{}, redisFlags(), gateway.AdmissionOff)
	if err != nil {
		t.Fatalf("the redis store refused --admission-mode=off: %v", err)
	}
	_ = closeFn()
}

// A typo in the store, an empty address and an unknown failure policy each stop the gateway rather than run something else.
func TestInstallRateLimiterRefusesWhatItCannotMean(t *testing.T) {
	unknown := redisFlags()
	unknown.store = "redsi"
	noAddr := redisFlags()
	noAddr.redis.Addr = ""
	badPolicy := redisFlags()
	badPolicy.redis.FailurePolicy = "open"
	noTimeout := redisFlags()
	noTimeout.redis.Timeout = 0
	noColon := redisFlags()
	noColon.redis.KeyPrefix = "app"
	for name, f := range map[string]rateLimitFlags{
		"key prefix without its colon": noColon,
		"unknown store":                unknown, "no address": noAddr, "unknown policy": badPolicy, "zero timeout": noTimeout,
	} {
		if _, err := installRateLimiter(&gateway.Server{}, f, gateway.AdmissionOff); err == nil {
			t.Errorf("%s: the gateway would have started", name)
		}
	}
}

// An empty or missing password file stops the gateway: connecting without a password would fail every call,
// and the local policy would serve through it with nothing but a counter to say so.
func TestInstallRateLimiterRefusesAnEmptyPasswordFile(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{empty, filepath.Join(dir, "missing")} {
		f := redisFlags()
		f.passwordFile = path
		if _, err := installRateLimiter(&gateway.Server{}, f, gateway.AdmissionOff); err == nil {
			t.Errorf("password file %s: the gateway would have started", path)
		}
	}
	good := filepath.Join(dir, "good")
	if err := os.WriteFile(good, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := redisFlags()
	f.passwordFile = good
	closeFn, err := installRateLimiter(&gateway.Server{}, f, gateway.AdmissionOff)
	if err != nil {
		t.Fatalf("a password file with a password was refused: %v", err)
	}
	_ = closeFn()
}

// A CA file the gateway cannot use stops it, and so does one given without the flag that turns TLS on.
// Mutation that turns this red: ignore the CA file when TLS is off.
func TestInstallRateLimiterRefusesACAFileItCannotUse(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty.pem")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, set := range map[string]func(*rateLimitFlags){
		"no certificate": func(f *rateLimitFlags) { f.tls, f.caFile = true, empty },
		"missing":        func(f *rateLimitFlags) { f.tls, f.caFile = true, empty+".missing" },
		"tls off":        func(f *rateLimitFlags) { f.caFile = empty },
	} {
		f := redisFlags()
		set(&f)
		if _, err := installRateLimiter(&gateway.Server{}, f, gateway.AdmissionOff); err == nil ||
			!strings.Contains(err.Error(), "--rate-limit-redis-ca-file") {
			t.Errorf("%s: want a refusal naming the flag, got %v", name, err)
		}
	}
	f := redisFlags()
	f.tls = true
	closeFn, err := installRateLimiter(&gateway.Server{}, f, gateway.AdmissionOff)
	if err != nil {
		t.Fatalf("TLS with the system's CAs was refused: %v", err)
	}
	_ = closeFn()
}

// The shipped manifest is the single-instance profile: the memory store, one replica, and Recreate so a rollout never
// runs two Pods at once.
// This is a check on the file, not on the cluster: nothing in the cluster stops a scale-up, and the comment in the
// manifest says so.
// Mutations that turn this red: set replicas to 2, drop the strategy, or add --rate-limit-store=redis to the args.
func TestGatewayManifestIsTheSingleInstanceProfile(t *testing.T) {
	b, err := os.ReadFile("../../config/gateway/deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var d appsv1.Deployment
	if err := yaml.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	if d.Spec.Replicas == nil || *d.Spec.Replicas != 1 {
		t.Errorf("replicas is %v; the memory store multiplies every tenant's limit by the replica count", d.Spec.Replicas)
	}
	if d.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Errorf("strategy is %q; a RollingUpdate surge runs two gateways during every rollout", d.Spec.Strategy.Type)
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		for _, a := range append(append([]string{}, c.Command...), c.Args...) {
			if strings.HasPrefix(a, "--rate-limit-store") && a != "--rate-limit-store="+rateLimitStoreMemory {
				t.Errorf("container %s runs %s, which is not the single-instance profile", c.Name, a)
			}
		}
	}
}

// The flag defaults are the ones the design page states, so the page and the binary cannot drift apart unnoticed.
func TestRedisDefaultsMatchTheDesign(t *testing.T) {
	if gateway.DefaultRedisTimeout != 100*time.Millisecond {
		t.Errorf("default timeout %s, the design states 100ms", gateway.DefaultRedisTimeout)
	}
	if !strings.HasSuffix(gateway.DefaultRedisKeyPrefix, ":v1:") {
		t.Errorf("default prefix %q carries no layout version", gateway.DefaultRedisKeyPrefix)
	}
}
