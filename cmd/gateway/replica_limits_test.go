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
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// replicaLimitGauge reads the bound the gateway package last installed, which is the only place this package can see it.
func replicaLimitGauge(t *testing.T) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "gpuaas_gateway_replica_requests_limit" {
			return f.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatal("the gateway exposes no gpuaas_gateway_replica_requests_limit")
	return 0
}

// The flags reach the Server through installHeldLimits, so a pair it let through unchecked would start a gateway
// whose tenant share can never be reached.
// Mutation that turns this red: drop the SetReplicaLimits call from installHeldLimits.
func TestHeldLimitsInstallTheReplicaBoundAndRefuseABadPair(t *testing.T) {
	memory := rateLimitFlags{store: rateLimitStoreMemory}
	if _, err := installHeldLimits(&gateway.Server{}, gateway.ReplicaLimits{Requests: 2, TenantRequests: 3}, memory, inflightFlags{}); err == nil {
		t.Fatal("a tenant share above the replica bound was accepted")
	}
	if _, err := installHeldLimits(&gateway.Server{}, gateway.ReplicaLimits{Requests: 7, TenantRequests: 3}, memory, inflightFlags{}); err != nil {
		t.Fatalf("a valid pair was refused: %v", err)
	}
	if got := replicaLimitGauge(t); got != 7 {
		t.Fatalf("the installed bound reads %v, want 7", got)
	}
	// Zero is the default and must stay a gateway with no bound.
	if _, err := installHeldLimits(&gateway.Server{}, gateway.ReplicaLimits{}, memory, inflightFlags{}); err != nil {
		t.Fatalf("no bound was refused: %v", err)
	}
	if got := replicaLimitGauge(t); got != 0 {
		t.Fatalf("no bound reads %v, want 0", got)
	}
}
