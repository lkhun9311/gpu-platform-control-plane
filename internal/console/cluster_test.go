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

package console

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

// hidden stands in every fixture for what a spec holds and no answer may: an environment value, a command, an image, an annotation.
const hidden = "PLANTED-SPEC-VALUE"

const (
	opsNodes      = "/api/v1/ops/nodes"
	opsQueues     = "/api/v1/ops/queues"
	opsWaiting    = "/api/v1/ops/waiting-workloads"
	opsTraining   = "/api/v1/ops/training-jobs"
	opsQuotas     = "/api/v1/ops/quotas"
	opsRecovery   = "/api/v1/ops/recovery-tests"
	opsDeployment = "/api/v1/ops/deployments/serve-a/chat"

	oneDeployment = platformAPI + "/namespaces/serve-a/inferencedeployments/chat"
)

const (
	podSpec = `{"nodeName":"n1","containers":[{"name":"c","image":"` + hidden + `","command":["` + hidden + `"],"env":[{"name":"K","value":"` + hidden + `"}],"resources":{"requests":{"nvidia.com/gpu":"2"},"limits":{"nvidia.com/gpu":"2"}}}]}`
	owned   = `"ownerReferences":[{"apiVersion":"platform.lkhun9311.github.io/v1","kind":"GPUQuotaPolicy","name":"POLICY","uid":"uid-POLICY","controller":true}]`
	odd     = `"annotations":{"note":"` + hidden + `"}`
)

func ownedByPolicy(name string) string { return strings.ReplaceAll(owned, "POLICY", name) }

// clusterItems is a small cluster, by the path of each list.
func clusterItems() map[string][]string {
	return map[string][]string{
		nodeKind.path: {
			`{"metadata":{"name":"n1","labels":{"nvidia.com/gpu.product":"A10G","node.kubernetes.io/instance-type":"m1"},` + odd + `},"spec":{},"status":{"capacity":{"cpu":"8","nvidia.com/gpu":"4"},"allocatable":{"nvidia.com/gpu":"3"},"conditions":[{"type":"Ready","status":"True"}]}}`,
			`{"metadata":{"name":"cpu-only"},"spec":{},"status":{"capacity":{"cpu":"8"}}}`,
			`{"metadata":{"name":"n2"},"spec":{"unschedulable":true},"status":{"capacity":{"cpu":"8"},"conditions":[{"type":"Ready","status":"Unknown"}]}}`,
		},
		nodeHealthKind.path: {
			`{"metadata":{"name":"h2"},"spec":{"nodeName":"n2","gpuClass":"a10g"},"status":{"phase":"Quarantine","faultSignal":{"source":"dcgm","code":"XID 79"},"lastTransitionTime":"2026-12-28T00:00:00Z"}}`,
		},
		placedPods.path: {
			`{"metadata":{"name":"engine","namespace":"serve-a",` + odd + `},"spec":` + podSpec + `,"status":{"phase":"Running"}}`,
			`{"metadata":{"name":"stray","namespace":"nobodys"},"spec":` + podSpec + `,"status":{"phase":"Pending"}}`,
			`{"metadata":{"name":"cpu","namespace":"serve-a"},"spec":{"nodeName":"n1","containers":[{"name":"c"}]}}`,
		},
		policyKind.path: {
			`{"metadata":{"name":"serve-a","uid":"uid-serve-a"},"spec":{"tenant":"team-a","targetNamespace":"serve-a","limits":{"gpuCount":4},"rateLimit":{"requestsPerMinute":60,"burst":10}},"status":{"phase":"Synced","conditions":[{"type":"Synced","status":"True","reason":"Synced","message":"","lastTransitionTime":"2026-12-28T00:00:00Z"}]}}`,
			`{"metadata":{"name":"train-b","uid":"uid-train-b"},"spec":{"tenant":"team-b","targetNamespace":"train-b","trainingQuota":true,"limits":{"gpuCount":8}},"status":{"phase":"Synced"}}`,
			`{"metadata":{"name":"new-c","uid":"uid-new-c"},"spec":{"tenant":"team-c","targetNamespace":"c","limits":{"gpuCount":1}},"status":{"phase":"Degraded","conditions":[{"type":"Synced","status":"False","reason":"QuotaConflict","message":"it exists already","lastTransitionTime":"2026-12-28T00:00:00Z"}]}}`,
		},
		namespaceQuota.path: {
			`{"metadata":{"name":"gpuquota-serve-a","namespace":"serve-a",` + ownedByPolicy("serve-a") + `},"status":{"used":{"requests.nvidia.com/gpu":"2"}}}`,
			`{"metadata":{"name":"gpuquota-new-c","namespace":"c"},"status":{"used":{"requests.nvidia.com/gpu":"7"}}}`,
		},
		clusterQueueKind.path: {
			`{"metadata":{"name":"gpu-team-b",` + odd + `,` + ownedByPolicy("train-b") + `},"spec":{"cohort":"gpu-platform","resourceGroups":[{"coveredResources":["nvidia.com/gpu"],"flavors":[{"name":"gpu","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}]}]},"status":{"conditions":[{"type":"Active","status":"True","reason":"Ready","message":"ok","lastTransitionTime":"2026-12-28T00:00:00Z"}],"flavorsUsage":[{"name":"gpu","resources":[{"name":"nvidia.com/gpu","total":"9","borrowed":"1"}]}],"pendingWorkloads":2,"admittedWorkloads":3}}`,
			`{"metadata":{"name":"untouched"},"spec":{}}`,
		},
		localQueueKind.path: {
			`{"metadata":{"name":"gpu-team-b","namespace":"train-b"},"spec":{"clusterQueue":"gpu-team-b"},"status":{"conditions":[{"type":"Active","status":"False","reason":"ClusterQueueIsInactive","message":"stopped","lastTransitionTime":"2026-12-28T00:00:00Z"}],"flavorUsage":[{"name":"gpu","resources":[{"name":"nvidia.com/gpu","total":"9"}]}],"pendingWorkloads":2,"admittedWorkloads":3}}`,
		},
		workloadKind.path: {
			workload("later", "2026-12-28T02:00:00Z", `{"type":"QuotaReserved","status":"False","reason":"Pending","message":"insufficient unused quota for nvidia.com/gpu, 4 more needed","lastTransitionTime":"2026-12-28T02:00:01Z"}`),
			workload("first", "2026-12-28T01:00:00Z", `{"type":"Evicted","status":"True","reason":"Preempted","message":"m","lastTransitionTime":"2026-12-28T01:30:00Z"}`),
			workload("runs", "2026-12-28T00:00:00Z", `{"type":"Admitted","status":"True","reason":"Admitted","message":"m","lastTransitionTime":"2026-12-28T00:00:00Z"}`),
			workload("done", "2026-12-28T00:00:00Z", `{"type":"Finished","status":"True","reason":"Succeeded","message":"m","lastTransitionTime":"2026-12-28T00:00:00Z"}`),
			workload("checked", "2026-12-28T03:00:00Z", `{"type":"QuotaReserved","status":"True","reason":"QuotaReserved","message":"m","lastTransitionTime":"2026-12-28T03:00:01Z"}`),
		},
		trainingKind.path: {
			`{"metadata":{"name":"old","namespace":"train-b","creationTimestamp":"2026-12-27T00:00:00Z"},"spec":{"queue":"gpu-team-b","image":"` + hidden + `","command":["` + hidden + `"],"gpuCount":1,"parallelism":3},"status":{"phase":"Pending"}}`,
			`{"metadata":{"name":"ddp","namespace":"train-b","creationTimestamp":"2026-12-28T00:00:00Z",` + odd + `},"spec":{"queue":"gpu-team-b","image":"` + hidden + `","command":["` + hidden + `"],"gpuCount":2,"stateVolume":{"claimName":"` + hidden + `","mountPath":"/state"},"distributed":{"worldSize":4,"maxRestarts":2}},"status":{"phase":"Running","readyRanks":0,"admittedAt":"2026-12-28T00:01:00Z","runningObservedAt":"2026-12-28T00:01:03Z","admitToRunningSeconds":"2.180","attempts":[{"number":1,"state":"Stopped","trigger":"NodeFault","nodes":["n1"],"jobUID":"` + hidden + `"},{"number":2,"state":"Active"}]}}`,
		},
		recoveryKind.path: {
			`{"metadata":{"name":"kill","namespace":"serve-a","creationTimestamp":"2026-12-28T00:00:00Z",` + odd + `},"spec":{"scenario":"ServingPodKilled","target":{"kind":"InferenceDeployment","name":"chat","namespace":"serve-a"},"observationWindowSeconds":300,"recoversWithinSeconds":120},"status":{"phase":"Complete","verdict":"Recovered","observedUnhealthy":true,"recoveredAtSeconds":41,"relapsedAtSeconds":200,"startedAt":"2026-12-28T00:00:01Z"}}`,
			`{"metadata":{"name":"unseen","namespace":"serve-a","creationTimestamp":"2026-12-29T00:00:00Z"},"spec":{"scenario":"DegradedNode","target":{"kind":"NodeHealth","name":"h2"},"observationWindowSeconds":60,"recoversWithinSeconds":30},"status":{"phase":"Refused","reason":"nobody was watching"}}`,
		},
	}
}

func workload(name, created, conditions string) string {
	return `{"metadata":{"name":"job-` + name + `","namespace":"train-b","creationTimestamp":"` + created + `",` + odd + `,"ownerReferences":[{"apiVersion":"batch/v1","kind":"Job","name":"` + name + `","uid":"u","controller":true}]},"spec":{"queueName":"gpu-team-b","priority":5,"podSets":[{"name":"main","count":2,"template":{"spec":` + podSpec + `}}]},"status":{"conditions":[` + conditions + `]}}`
}

const deploymentObject = `{"metadata":{"name":"chat","namespace":"serve-a","uid":"u1","generation":7,"creationTimestamp":"2026-12-27T00:00:00Z","labels":{"platform.lkhun9311.github.io/release-owner":"control-api"},"annotations":{"note":"` + hidden + `",
"platform.lkhun9311.github.io/release":"{\"id\":\"r7\",\"uid\":\"u1\",\"generation\":7,\"image\":\"` + hidden + `\",\"storageUri\":\"` + hidden + `\"}",
"platform.lkhun9311.github.io/previous-release":"{\"id\":\"r6\",\"image\":\"` + hidden + `\"}"}},
"spec":{"model":{"name":"chat-model","storageUri":"` + hidden + `"},"image":"` + hidden + `","gpuClass":"a10g","gpuCount":1,"replicas":2,"engine":{"vllm":{"profile":"Balanced","modelRevision":"abc"},"rollout":"SurgeFirst"},"routing":{"policy":"LeastLoad"},"autoscaling":{"minReplicas":1,"maxReplicas":4}},
"status":{"phase":"Ready","observedGeneration":7,"readyReplicas":2,"url":"` + hidden + `","autoscaling":{"desiredReplicas":2,"readEngines":2},"conditions":[{"type":"Available","status":"True","reason":"MinimumReplicasAvailable","message":"ok","observedGeneration":7,"lastTransitionTime":"2026-12-28T00:00:00Z"}]}}`

// apiserver stands in for kubectl proxy.
type apiserver struct {
	*httptest.Server
	mu    sync.Mutex
	items map[string][]string
	// instead, when set, answers every request.
	instead http.HandlerFunc
	seen    []*url.URL
}

func newAPIServer(t *testing.T) *apiserver {
	t.Helper()
	a := &apiserver{items: clusterItems()}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.seen = append(a.seen, r.URL)
		if a.instead != nil {
			a.instead(w, r)
			return
		}
		if r.URL.Path == oneDeployment {
			_, _ = w.Write([]byte(deploymentObject))
			return
		}
		items, ok := a.items[r.URL.Path]
		if !ok {
			http.Error(w, planted, http.StatusNotFound)
			return
		}
		// It pages as the apiserver does, with a token that only it can read.
		from, _ := strconv.Atoi(r.URL.Query().Get("continue"))
		size, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		to, next := min(from+size, len(items)), ""
		if to < len(items) {
			next = strconv.Itoa(to)
		}
		_, _ = fmt.Fprintf(w, `{"kind":"AnyList","apiVersion":"v1","metadata":{"continue":%q},"items":[%s]}`, next, strings.Join(items[from:to], ","))
	}))
	t.Cleanup(a.Close)
	return a
}

func clusterRig(t *testing.T) (*rig, *apiserver) {
	t.Helper()
	a := newAPIServer(t)
	r := newRig(t, func(c *Config) { c.KubernetesURL = a.URL })
	r.signIn(adminUser)
	return r, a
}

var clusterPaths = []string{opsNodes, opsQueues, opsWaiting, opsTraining, opsQuotas, opsRecovery, opsDeployment}

// TestOnlyAnAdministratorReadsTheCluster asks every route that exists as everyone who may not read it.
//
// Mutation that turns it red: register a route of clusterRoutes without opsRead.
func TestOnlyAnAdministratorReadsTheCluster(t *testing.T) {
	r, a := clusterRig(t)
	fill := strings.NewReplacer("{namespace}", "serve-a", "{name}", "chat")
	routes := []string{}
	for path := range r.server.clusterRoutes() {
		routes = append(routes, fill.Replace(path))
	}
	slices.Sort(routes)
	if want := slices.Sorted(slices.Values(clusterPaths)); !slices.Equal(routes, want) {
		t.Fatalf("the routes are %v, and this test asks %v", routes, want)
	}
	for _, path := range routes {
		if got := r.status(path); got != http.StatusOK {
			t.Errorf("%s answered %d to an administrator", path, got)
		}
	}
	a.seen = nil
	for who, as := range map[string]map[string]any{
		"a tenant's administrator": {"admin": false, "tenant": "team-a", "chat": true},
		"a viewer":                 {"admin": false, "tenant": "team-a"},
		"billing's account":        {"admin": false, "tenant": nil},
	} {
		r.newBrowser()
		r.signIn(tenantUser)
		r.api.as = as
		for _, path := range routes {
			if got := r.status(path); got != http.StatusForbidden {
				t.Errorf("%s answered %d to %s", path, got, who)
			}
		}
		r.api.as = nil
	}
	r.newBrowser()
	for _, path := range routes {
		if got := r.status(path); got != http.StatusUnauthorized {
			t.Errorf("%s answered %d to nobody", path, got)
		}
	}
	if len(a.seen) != 0 {
		t.Errorf("the cluster was asked %d times for somebody who may not read it", len(a.seen))
	}
}

// TestNoClusterAnswerHoldsWhatASpecHolds reads objects that are full of what must not leave the server.
//
// Mutation that turns it red: answer the Pod, the Workload or the InferenceDeployment itself.
func TestNoClusterAnswerHoldsWhatASpecHolds(t *testing.T) {
	r, _ := clusterRig(t)
	for _, path := range clusterPaths {
		res, body := r.do(http.MethodGet, path, nil)
		if res.StatusCode != http.StatusOK || strings.Contains(body, `"missing"`) {
			t.Errorf("%s answered %d %s", path, res.StatusCode, body)
		}
		if strings.Contains(body, hidden) {
			t.Errorf("%s holds a value of a spec or an annotation: %s", path, body)
		}
	}
}

// TestTheBrowserCannotSteerAClusterRead holds that a query is refused and that what the cluster is asked is this server's own.
//
// Mutation that turns it red: drop noParams from clusterRoutes; send r.URL.RawQuery on.
func TestTheBrowserCannotSteerAClusterRead(t *testing.T) {
	r, a := clusterRig(t)
	for _, path := range clusterPaths {
		for _, query := range []string{"?limit=1", "?fieldSelector=a%3Db", "?watch=1&watch=1", "?%zz"} {
			if got := r.status(path + query); got != http.StatusBadRequest {
				t.Errorf("%s answered %d", path+query, got)
			}
		}
	}
	for _, path := range []string{
		"/api/v1/ops/deployments/serve-a/..%2f..%2fsecrets", "/api/v1/ops/deployments/%2e%2e%2fkube-system/chat",
		"/api/v1/ops/deployments/serve-a/chat%3Fwatch=1", "/api/v1/ops/deployments/Serve/chat",
	} {
		if got := r.status(path); got != http.StatusBadRequest {
			t.Errorf("%s answered %d", path, got)
		}
	}
	if len(a.seen) != 0 {
		t.Errorf("the cluster was asked %v", a.seen)
	}
	for _, path := range clusterPaths {
		r.status(path)
	}
	for _, u := range a.seen {
		if strings.Contains(u.Path, "secret") {
			t.Errorf("a Secret was asked for: %s", u)
		}
		if u.Path != oneDeployment && u.Query().Get("limit") != strconv.Itoa(clusterPage) {
			t.Errorf("%s was asked without a page size", u)
		}
	}
}

// TestAClusterThatDoesNotAnswerIsMissing holds that no failure reads as an empty cluster and that none is told in the cluster's words.
//
// Mutations that turn it red: drop the check of the list's kind; return the items of a failed read.
func TestAClusterThatDoesNotAnswerIsMissing(t *testing.T) {
	r, a := clusterRig(t)
	for name, answer := range map[string]http.HandlerFunc{
		"refusing": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, planted, http.StatusForbidden) },
		"failing":  func(w http.ResponseWriter, _ *http.Request) { http.Error(w, planted, http.StatusBadGateway) },
		"nonsense": says(planted),
		// It decodes without an error and holds no list.
		"another JSON": says(`{"kind":"Status","message":"` + planted + `"}`),
		"too large":    says(`{"kind":"AnyList","items":["` + strings.Repeat("x", maxSourceAnswer) + `"]}`),
	} {
		a.instead = answer
		for _, path := range clusterPaths {
			got := get[struct {
				Sources    map[string]opsSource
				Deployment *json.RawMessage
			}](r, path)
			if len(got.Sources) == 0 {
				t.Errorf("%s, %s: no source is named", path, name)
			}
			for source, said := range got.Sources {
				if said.State != incident.Missing || !strings.HasPrefix(said.Detail, source+": ") {
					t.Errorf("%s, %s: %s is told as %+v", path, name, source, said)
				}
				if strings.Contains(said.Detail, planted) || strings.Contains(said.Detail, "127.0.0.1") {
					t.Errorf("%s, %s: the cluster's own words are told: %s", path, name, said.Detail)
				}
			}
			if got.Deployment != nil {
				t.Errorf("%s: a deployment is told that nobody read", name)
			}
		}
	}
	a.instead = func(w http.ResponseWriter, _ *http.Request) { http.Error(w, planted, http.StatusNotFound) }
	if res, body := r.do(http.MethodGet, opsDeployment, nil); res.StatusCode != http.StatusNotFound || strings.Contains(body, planted) {
		t.Errorf("an absent deployment answered %d %s", res.StatusCode, body)
	}
	unset := newRig(t, func(c *Config) { c.KubernetesURL = "" })
	unset.signIn(adminUser)
	if got := get[nodeAnswer](unset, opsNodes); got.Sources["nodes"].Detail != "nodes: it is not configured" {
		t.Errorf("a console without a cluster says %+v", got.Sources)
	}
}

// TestAFigureWithoutItsSourceIsNotZero takes one source away at a time.
//
// Mutations that turn it red: fill gpusHeld without asking whether the Pods are known; count a cut list as whole in figures.
func TestAFigureWithoutItsSourceIsNotZero(t *testing.T) {
	r, a := clusterRig(t)
	delete(a.items, placedPods.path)
	delete(a.items, policyKind.path)
	n := get[nodeAnswer](r, opsNodes)
	if n.Sources["pods"].State != incident.Missing || n.Nodes[0].GPUsHeld != nil || *n.Nodes[0].GPUs != 4 {
		t.Errorf("without the Pods the nodes are %+v", n)
	}
	a.items = clusterItems()
	for len(a.items[placedPods.path]) <= maxClusterObjects {
		a.items[placedPods.path] = append(a.items[placedPods.path], a.items[placedPods.path]...)
	}
	n = get[nodeAnswer](r, opsNodes)
	if n.Sources["pods"].State != incident.Missing || n.Nodes[0].GPUsHeld != nil {
		t.Errorf("a part of the Pods is counted as all of them: %+v", n.Sources)
	}
	a.items = clusterItems()
	delete(a.items, namespaceQuota.path)
	for _, q := range get[quotaAnswer](r, opsQuotas).Quotas {
		if q.UsedFrom == usedInNamespace && q.GPUsUsed != nil {
			t.Errorf("%s uses %d GPUs without anything that counts them", q.Name, *q.GPUsUsed)
		}
	}
}

// Mutations that turn it red: stop at the first page; leave out the cut in listed.
func TestALongListIsReadPageByPageAndSaysWhenItWasCut(t *testing.T) {
	r, a := clusterRig(t)
	one := a.items[recoveryKind.path][0]
	many := func(n int) {
		a.items[recoveryKind.path] = nil
		for i := range n {
			a.items[recoveryKind.path] = append(a.items[recoveryKind.path], strings.Replace(one, `"kill"`, fmt.Sprintf(`"kill-%04d"`, i), 1))
		}
	}
	for n, want := range map[int]struct {
		rows int
		cut  bool
	}{clusterPage + 1: {clusterPage + 1, false}, maxListed: {maxListed, false}, maxListed + 1: {maxListed, true}, maxClusterObjects + 1: {maxListed, true}} {
		many(n)
		a.seen = nil
		if got := get[recoveryAnswer](r, opsRecovery); len(got.Tests) != want.rows || got.Truncated != want.cut {
			t.Errorf("of %d there are %d rows, cut %v; want %+v", n, len(got.Tests), got.Truncated, want)
		}
		if most := maxClusterObjects / clusterPage; len(a.seen) > most {
			t.Errorf("of %d the cluster was asked %d times", n, len(a.seen))
		}
	}
}

func value[T any](t *testing.T, what string, got *T) T {
	t.Helper()
	if got == nil {
		t.Fatalf("%s is not known", what)
	}
	return *got
}

func TestNodesAreJoinedWithTheirHealthAndTheirHolders(t *testing.T) {
	r, _ := clusterRig(t)
	got := get[nodeAnswer](r, opsNodes)
	if len(got.Nodes) != 2 || got.Nodes[0].Name != "n1" || got.Nodes[1].Name != "n2" {
		t.Fatalf("the nodes are %+v", got.Nodes)
	}
	n1, n2 := got.Nodes[0], got.Nodes[1]
	if value(t, "gpus", n1.GPUs) != 4 || value(t, "allocatable", n1.GPUsAllocatable) != 3 || value(t, "held", n1.GPUsHeld) != 4 || !value(t, "ready", n1.Ready) || n1.Health != nil {
		t.Errorf("n1 is %+v", n1)
	}
	if len(n1.Holders) != 2 || value(t, "the tenant", n1.Holders[0].Tenant) != "team-a" || n1.Holders[1].Tenant != nil {
		t.Errorf("n1 is held by %+v", n1.Holders)
	}
	// It is watched and reports no GPU, which is a fault and not a node without any.
	if n2.GPUs != nil || n2.Ready != nil || n2.Schedulable || value(t, "health", n2.Health).Phase != "Quarantine" || n2.Health.SignalCode != "XID 79" || n2.GPUClass != "a10g" {
		t.Errorf("n2 is %+v", n2)
	}
}

func TestQueuesAndWhatWaitsInThem(t *testing.T) {
	r, _ := clusterRig(t)
	q := get[queueAnswer](r, opsQueues)
	b, untouched := q.ClusterQueues[0], q.ClusterQueues[1]
	if value(t, "the tenant", b.Tenant) != "team-b" || value(t, "quota", b.GPUQuota) != 8 || value(t, "used", b.GPUsUsed) != 9 || value(t, "borrowed", b.GPUsBorrowed) != 1 || value(t, "waiting", b.Waiting) != 2 || value(t, "admitted", b.Admitted) != 3 {
		t.Errorf("the queue is %+v", b)
	}
	// Kueue has written nothing of it yet, and its counts would decode to zero.
	if untouched.Waiting != nil || untouched.Active != nil || untouched.GPUQuota != nil || untouched.GPUsUsed != nil {
		t.Errorf("a queue without a status is %+v", untouched)
	}
	if l := q.LocalQueues[0]; value(t, "active", l.Active) || l.Reason != "ClusterQueueIsInactive" || value(t, "used", l.GPUsUsed) != 9 {
		t.Errorf("the local queue is %+v", l)
	}

	w := get[waitingAnswer](r, opsWaiting).Workloads
	if len(w) != 3 || w[0].OwnerName != "first" || w[1].OwnerName != "later" || w[2].OwnerName != "checked" {
		t.Fatalf("what waits is %+v", w)
	}
	if w[0].EvictedFor != "Preempted" || w[0].GPUs != 4 || w[0].Reason != "" {
		t.Errorf("the first is %+v", w[0])
	}
	if w[1].Reason != "Pending" || !strings.Contains(w[1].Message, "4 more needed") || w[1].Stage != stageQueued || value(t, "the tenant", w[1].Tenant) != "team-b" {
		t.Errorf("the second is %+v", w[1])
	}
	if w[2].Stage != stageChecks {
		t.Errorf("one that has its quota is told as %s", w[2].Stage)
	}
}

// TestAnObjectOfARecreatedPolicyIsNotTheNewOnes shows a queue and a count that name a policy of the same name but another UID.
//
// Mutation that turns it red: join the owner by its name and not by its UID.
func TestAnObjectOfARecreatedPolicyIsNotTheNewOnes(t *testing.T) {
	r, a := clusterRig(t)
	stale := strings.ReplaceAll(ownedByPolicy("train-b"), "uid-train-b", "uid-before")
	a.items[clusterQueueKind.path] = []string{`{"metadata":{"name":"gpu-team-b",` + stale + `},"status":{"flavorsUsage":[{"name":"gpu","resources":[{"name":"nvidia.com/gpu","total":"9"}]}]}}`}
	a.items[namespaceQuota.path] = []string{`{"metadata":{"name":"gpuquota-serve-a","namespace":"serve-a",` + strings.ReplaceAll(ownedByPolicy("serve-a"), "uid-serve-a", "uid-before") + `},"status":{"used":{"requests.nvidia.com/gpu":"2"}}}`}
	if q := get[queueAnswer](r, opsQueues).ClusterQueues[0]; q.Tenant != nil {
		t.Errorf("the queue of a policy that was made again is told as team %s's", *q.Tenant)
	}
	for _, q := range get[quotaAnswer](r, opsQuotas).Quotas {
		if q.GPUsUsed != nil {
			t.Errorf("%s counts %d GPUs from an object of another owner", q.Name, *q.GPUsUsed)
		}
	}
}

func TestTrainingJobsQuotasAndRecoveryTests(t *testing.T) {
	r, _ := clusterRig(t)
	jobs := get[trainingAnswer](r, opsTraining).Jobs
	if len(jobs) != 2 || jobs[0].Name != "ddp" {
		t.Fatalf("the jobs are %+v", jobs)
	}
	if d := jobs[0]; d.GPUs != 8 || d.Pods != 4 || value(t, "ready ranks", d.ReadyRanks) != 0 || value(t, "the wait", d.AdmitToRunningSeconds) != "2.180" || len(d.Attempts) != 2 || d.Attempts[0].Trigger != "NodeFault" {
		t.Errorf("the group is %+v", d)
	}
	if j := jobs[1]; j.GPUs != 3 || j.ReadyRanks != nil || j.AdmitToRunningSeconds != nil {
		t.Errorf("the plain job is %+v", j)
	}

	by := map[string]quotaRow{}
	for _, q := range get[quotaAnswer](r, opsQuotas).Quotas {
		by[q.Tenant] = q
	}
	if a := by["team-a"]; value(t, "used", a.GPUsUsed) != 2 || a.UsedFrom != usedInNamespace || value(t, "the rate", a.RequestsPerMinute) != 60 {
		t.Errorf("team-a's quota is %+v", a)
	}
	if b := by["team-b"]; value(t, "used", b.GPUsUsed) != 9 || b.UsedFrom != usedInQueue || b.Burst != nil {
		t.Errorf("team-b's quota is %+v", b)
	}
	// The object of the right name is not the policy's own, so its count is of something else.
	if c := by["team-c"]; c.GPUsUsed != nil || c.Reason != "QuotaConflict" {
		t.Errorf("team-c's quota is %+v", c)
	}

	tests := get[recoveryAnswer](r, opsRecovery).Tests
	if tests[0].Verdict != nil || tests[0].Reason == "" || value(t, "the verdict", tests[1].Verdict) != "Recovered" || value(t, "recovered at", tests[1].RecoveredAtSeconds) != 41 || value(t, "relapsed at", tests[1].RelapsedAtSeconds) != 200 {
		t.Errorf("the recovery tests are %+v", tests)
	}
}

// Mutation that turns it red: use a release record whatever object's UID it carries.
func TestADeploymentsDetail(t *testing.T) {
	r, a := clusterRig(t)
	d := value(t, "the deployment", get[deploymentAnswer](r, opsDeployment).Deployment)
	if d.Engine.Kind != "vllm" || d.Engine.Profile != "Balanced" || d.Routing.Policy != "LeastLoad" || len(d.Conditions) != 1 {
		t.Errorf("the deployment is %+v", d)
	}
	// An autoscaler sets the count, so spec.replicas is not the target.
	if d.DesiredReplicas != nil || value(t, "autoscaling", d.Autoscaling).MaxReplicas != 4 || value(t, "the reading", d.Autoscaling.LastReading).EnginesRead != 2 {
		t.Errorf("its scaling is %+v, %v", d.Autoscaling, d.DesiredReplicas)
	}
	if want := (releaseDetail{Owner: "control-api", ID: "r7", Generation: 7, Current: true, PreviousID: "r6"}); d.Release != want {
		t.Errorf("its release is %+v", d.Release)
	}
	a.instead = says(strings.Replace(deploymentObject, `"uid":"u1"`, `"uid":"u2"`, 1))
	d = value(t, "the deployment", get[deploymentAnswer](r, opsDeployment).Deployment)
	if want := (releaseDetail{Owner: "control-api"}); d.Release != want {
		t.Errorf("another object's release is told as its own: %+v", d.Release)
	}
}
