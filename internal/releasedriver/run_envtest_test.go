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

package releasedriver

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
)

const (
	gatewayNS   = "gpu-platform-control-plane-system"
	metricToken = "metrics-token"
	tenantKey   = "tenant-key"
)

// stubGateway answers as one gateway process does: its counts on the metrics route, and what a deployment's replicas serve on the tenant route.
type stubGateway struct {
	mu      sync.Mutex
	start   string
	current string
	picks   map[string][2]int64
	down    bool
	scrapes int
	uids    map[string]string
	serving map[string]bool
}

func (g *stubGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.URL.Path == "/metrics" {
		g.scrapes++
		if g.down || r.Header.Get("Authorization") != "Bearer "+metricToken {
			http.Error(w, "no", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, "# TYPE %s gauge\n%s %s\n", releasesteps.SeriesProcessStart, releasesteps.SeriesProcessStart, g.start)
		fmt.Fprintf(w, "# TYPE %s gauge\n# TYPE %s counter\n", releasesteps.SeriesStepEpoch, releasesteps.SeriesStepPicks)
		if g.current != "" {
			fmt.Fprintf(w, "%s{namespace=\"tenant\",model=\"m\",epoch=%q} 1\n", releasesteps.SeriesStepEpoch, g.current)
		}
		for epoch, c := range g.picks {
			for outcome, n := range map[string]int64{releasesteps.OutcomeStarted: c[0] + c[1], releasesteps.OutcomeOK: c[0], releasesteps.OutcomeFailed: c[1], releasesteps.OutcomeUnjudged: 0} {
				fmt.Fprintf(w, "%s{namespace=\"tenant\",name=\"m-2\",uid=%q,epoch=%q,outcome=%q} %d\n", releasesteps.SeriesStepPicks, g.uids["m-2"], epoch, outcome, n)
			}
		}
		return
	}
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/gpuaas/deployments/"), "/served-revision")
	if r.Header.Get("Authorization") != "Bearer "+tenantKey || g.uids[name] == "" {
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "tenant", "name": name, "uid": g.uids[name], "generation": 1, "uncovered": []string{}, "refusal": "",
		"replicas": []map[string]any{{"pod": name + "-0", "podUID": "uid-" + name + "-0", "answered": g.serving[name], "artifact": "art-" + name}}})
}

// shippedDriverRBAC reads the rules config/release-steps gives the release identity.
func shippedDriverRBAC(t *testing.T) (rbacv1.ClusterRole, rbacv1.Role) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "release-steps", "driver.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var clusterRole rbacv1.ClusterRole
	var role rbacv1.Role
	found := 0
	for doc := range strings.SplitSeq(string(raw), "\n---\n") {
		var meta metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatal(err)
		}
		switch meta.Kind {
		case "ClusterRole":
			found++
			err = yaml.UnmarshalStrict([]byte(doc), &clusterRole)
		case "Role":
			found++
			err = yaml.UnmarshalStrict([]byte(doc), &role)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if found != 2 || role.Namespace != gatewayNS {
		t.Fatalf("config/release-steps/driver.yaml holds %d of the ClusterRole and Role this test reads, the Role in %q", found, role.Namespace)
	}
	return clusterRole, role
}

// The loop under the shipped rules, on a real API server: a release runs to its end across a driver that is replaced, and no rule is spare.
func TestTheLoopRunsUnderTheShippedRules(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		assets = filepath.Join("..", "..", "bin", "k8s", "1.36.2-linux-amd64")
	}
	if _, err := os.Stat(filepath.Join(assets, "kube-apiserver")); err != nil {
		t.Fatalf("no envtest binaries at %s (set KUBEBUILDER_ASSETS or run make setup-envtest): %v", assets, err)
	}
	env := &envtest.Environment{BinaryAssetsDirectory: assets,
		CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	defer func() { _ = env.Stop() }()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	gw := &stubGateway{start: "1.7e+09", picks: map[string][2]int64{}, uids: map[string]string{}, serving: map[string]bool{"m-1": true, "m-2": true}}
	srv := httptest.NewServer(gw)
	defer srv.Close()
	host, portText, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	port, _ := strconv.Atoi(portText)

	clusterRole, role := shippedDriverRBAC(t)
	// identity makes a user with the shipped rules after edit took something out of them.
	identity := func(name string, edit func(*rbacv1.ClusterRole, *rbacv1.Role)) client.Client {
		t.Helper()
		cr, r := clusterRole.DeepCopy(), role.DeepCopy()
		cr.Name, r.Name = name, name
		if edit != nil {
			edit(cr, r)
		}
		subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}}
		for _, o := range []client.Object{cr, r,
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, Subjects: subjects, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: gatewayNS}, Subjects: subjects, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}}} {
			if err := admin.Create(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
		user, err := env.AddUser(envtest.User{Name: name}, nil)
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New(user.Config(), client.Options{Scheme: scheme})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	without := func(verb string) func(*rbacv1.ClusterRole, *rbacv1.Role) {
		return func(cr *rbacv1.ClusterRole, _ *rbacv1.Role) {
			var kept []string
			for _, v := range cr.Rules[0].Verbs {
				if v != verb {
					kept = append(kept, v)
				}
			}
			cr.Rules[0].Verbs = kept
		}
	}

	for _, ns := range []string{gatewayNS, "tenant"} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	// Three Pods carry the gateway's labels: one that runs, one whose container has ended, and one of another component that runs.
	pod := func(name, component string, running bool) {
		t.Helper()
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: gatewayNS, Labels: map[string]string{"app.kubernetes.io/component": component}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "gateway", Image: "gateway:1"}}}}
		if err := admin.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
		p.Status.PodIP = host
		st := corev1.ContainerStatus{Name: "gateway"}
		if running {
			st.State.Running = &corev1.ContainerStateRunning{}
		} else {
			st.State.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1}
		}
		p.Status.ContainerStatuses = []corev1.ContainerStatus{st}
		if err := admin.Status().Update(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	pod("gateway-a", "gateway", true)
	pod("gateway-ended", "gateway", false)
	pod("manager", "manager", true)
	for _, name := range []string{"m-1", "m-2"} {
		d := &platformv1.InferenceDeployment{Spec: platformv1.InferenceDeploymentSpec{Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://models/" + name},
			Image: "registry.example/engine:1", GPUCount: 1, Replicas: 1}}
		d.Namespace, d.Name, d.Labels = "tenant", name, map[string]string{releasesteps.OwnerLabel: releasesteps.OwnerValue}
		if err := admin.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
		gw.uids[name] = string(d.UID)
		// The API server stamps creation to the second, and the candidate has to be the younger.
		time.Sleep(1100 * time.Millisecond)
	}

	dir := t.TempDir()
	for name, text := range map[string]string{"tenant": tenantKey, "metrics": metricToken, "budget": "ok\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	// driver is a process started anew: it holds nothing an earlier one read.
	driver := func(c client.Client) *releasesteps.Driver {
		hc := &http.Client{Timeout: 5 * time.Second}
		return &releasesteps.Driver{Client: c, Now: clock, Budget: FileBudget{Path: filepath.Join(dir, "budget")},
			Evidence: &releasesteps.GatewayEvidence{Replicas: PodReplicas(c, gatewayNS, map[string]string{"app.kubernetes.io/component": "gateway"}, "gateway", port),
				Scrape: HTTPScrape(hc, filepath.Join(dir, "metrics"))},
			Prover: &ServedProver{URL: srv.URL, HTTP: hc, Key: KeysIn(dir), Now: clock}}
	}
	var events []Event
	runner := func(c client.Client) *Runner {
		return &Runner{Client: c, Driver: driver(c), Report: func(e Event) { events = append(events, e) }}
	}
	plan := releasesteps.Plan{Steps: []releasesteps.Step{{Weight: 10, Observe: time.Minute}, {Weight: 100, Observe: time.Minute}},
		MinSamples: 20, MaxErrorPermille: 50, Grace: 30 * time.Second, ProofMaxAge: time.Minute}
	key := types.NamespacedName{Namespace: "tenant", Name: "m-2"}
	weight := func() string {
		t.Helper()
		var d platformv1.InferenceDeployment
		if err := admin.Get(ctx, key, &d); err != nil {
			t.Fatal(err)
		}
		return d.Annotations[releasesteps.WeightAnnotation]
	}
	// epoch is the full name of the release's n-th epoch, read from what the driver wrote: everything before the number stays the same.
	epoch := func(n int) string {
		t.Helper()
		sh, ok := releasesteps.ParseShare(weight())
		if !ok || !strings.HasPrefix(sh.Epoch, "r1-") {
			t.Fatalf("the weight %q names no epoch of r1", weight())
		}
		return sh.Epoch[:strings.LastIndexByte(sh.Epoch, '.')+1] + strconv.Itoa(n)
	}

	// Each right is one the driver uses: without it the start is refused by the API server and nothing is written.
	for _, verb := range []string{"get", "list", "update"} {
		c := identity("no-"+verb, without(verb))
		_, err := driver(c).Begin(ctx, key, "m-1", "r1", plan, "art-m-2", "")
		if !apierrors.IsForbidden(err) || weight() != "" {
			t.Fatalf("without %s the start was not refused by the API server: %v, weight %q", verb, err, weight())
		}
	}
	noPods := identity("no-pods", func(_ *rbacv1.ClusterRole, r *rbacv1.Role) { r.Rules = nil })
	if _, err := driver(noPods).Begin(ctx, key, "m-1", "r1", plan, "art-m-2", ""); err == nil || !strings.Contains(err.Error(), "list the gateway replicas") || weight() != "" {
		t.Fatalf("without the Pods of the gateway the start was not refused: %v, weight %q", err, weight())
	}

	shipped := identity("release-identity", nil)
	// A gateway replica that cannot be read refuses the start, because its picks would be in no cohort's record.
	gw.down = true
	if _, err := driver(shipped).Begin(ctx, key, "m-1", "r1", plan, "art-m-2", ""); err == nil || weight() != "" {
		t.Fatalf("with a gateway replica unread the release began: %v, weight %q", err, weight())
	}
	gw.down = false
	s, err := driver(shipped).Begin(ctx, key, "m-1", "r1", plan, "art-m-2", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Gateways) != 1 || !strings.HasSuffix(s.Gateways[0], "@1700000000") || s.StableArtifact != "art-m-1" || !strings.HasPrefix(weight(), "10/") {
		t.Fatalf("the release began as %+v with the weight %q", s, weight())
	}

	// The gateway follows the weight the way the real one does: it credits the epoch on the object.
	follow := func(ok, failed int64) {
		t.Helper()
		gw.mu.Lock()
		defer gw.mu.Unlock()
		parts := strings.Split(weight(), "/")
		gw.current = parts[2]
		c := gw.picks[gw.current]
		gw.picks[gw.current] = [2]int64{c[0] + ok, c[1] + failed}
	}
	round := func(r *Runner) releasesteps.Action {
		t.Helper()
		before := len(events)
		if n, err := r.Round(ctx); err != nil || n != 1 {
			t.Fatalf("Round found %d releases: %v", n, err)
		}
		if len(events) == before {
			return releasesteps.ActionWait
		}
		if e := events[len(events)-1]; e.Error != "" {
			t.Fatalf("the round failed: %s", e.Error)
		}
		return releasesteps.Action(events[len(events)-1].Action)
	}
	first := runner(shipped)
	follow(30, 0)
	if a := round(first); a != releasesteps.ActionWait {
		t.Fatalf("inside the first step the loop did %s", a)
	}
	// A wait that repeats is said once.
	said := len(events)
	round(first)
	if len(events) != said {
		t.Fatalf("a repeated wait was reported again: %+v", events[said:])
	}
	now = now.Add(time.Minute)
	if a := round(first); a != releasesteps.ActionCloseEpoch {
		t.Fatalf("at the end of the first step the loop did %s", a)
	}
	follow(0, 0)

	// The driver dies here, between closing the cohort and judging it, and another process goes on from the record.
	second := runner(shipped)
	now = now.Add(time.Second)
	if a := round(second); a != releasesteps.ActionAdvance || !strings.HasPrefix(weight(), "100/") || !strings.HasSuffix(weight(), "/"+epoch(3)) {
		t.Fatalf("the second driver did %s, weight %q", a, weight())
	}
	follow(40, 0)
	now = now.Add(time.Minute)
	if a := round(second); a != releasesteps.ActionCloseEpoch {
		t.Fatalf("at the end of the second step the loop did %s", a)
	}
	follow(0, 0)
	now = now.Add(time.Second)
	if a := round(second); a != releasesteps.ActionComplete || !strings.HasPrefix(weight(), "100/") {
		t.Fatalf("the last round did %s, weight %q", a, weight())
	}
	// A release that is over is still found, and the gateway is not asked on its account.
	// What the reader kept of its counts is dropped with it.
	reader := second.Driver.Evidence.(*releasesteps.GatewayEvidence)
	if reader.Remembered() != 1 {
		t.Fatalf("while the release ran the reader kept the counts of %d backends", reader.Remembered())
	}
	asked := gw.scrapes
	if n, err := second.Round(ctx); err != nil || n != 1 || gw.scrapes != asked {
		t.Fatalf("after the end a round found %d releases and read the gateway %d times: %v", n, gw.scrapes-asked, err)
	}
	if reader.Remembered() != 0 {
		t.Fatalf("after the end the reader still keeps the counts of %d backends", reader.Remembered())
	}
	// Each step was taken once: the weights the two drivers wrote, in order, with no epoch twice.
	var wrote []string
	for _, e := range events {
		if e.Action != string(releasesteps.ActionWait) {
			wrote = append(wrote, fmt.Sprintf("%s %d %s", e.Action, e.Weight, e.Epoch))
		}
	}
	want := []string{"close-epoch 10 " + epoch(2), "advance 100 " + epoch(3), "close-epoch 100 " + epoch(4), "complete 100 " + epoch(4)}
	if strings.Join(wrote, ", ") != strings.Join(want, ", ") {
		t.Fatalf("the loop wrote %v, want %v", wrote, want)
	}

	// What the identity gained is this and no more.
	for what, err := range map[string]error{
		"delete a deployment":           shipped.Delete(ctx, &platformv1.InferenceDeployment{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "m-1"}}),
		"create a deployment":           shipped.Create(ctx, &platformv1.InferenceDeployment{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "m-3"}}),
		"read one Pod by name":          shipped.Get(ctx, types.NamespacedName{Namespace: gatewayNS, Name: "gateway-a"}, &corev1.Pod{}),
		"list Pods of a tenant":         shipped.List(ctx, &corev1.PodList{}, client.InNamespace("tenant")),
		"list Pods of every namespace":  shipped.List(ctx, &corev1.PodList{}),
		"list Secrets beside a gateway": shipped.List(ctx, &corev1.SecretList{}, client.InNamespace(gatewayNS)),
	} {
		if !apierrors.IsForbidden(err) {
			t.Errorf("the release identity could %s (err=%v)", what, err)
		}
	}
}

// A budget nobody can read holds a release like one that is spent.
func TestABudgetFileSaysOnlyWhatItHolds(t *testing.T) {
	dir := t.TempDir()
	for text, want := range map[string]releasesteps.BudgetState{"ok\n": releasesteps.BudgetOK, "spent": releasesteps.BudgetSpent,
		"": releasesteps.BudgetUnknown, "OK": releasesteps.BudgetUnknown, "ok spent": releasesteps.BudgetUnknown, "unknown": releasesteps.BudgetUnknown} {
		path := filepath.Join(dir, "state")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := (FileBudget{Path: path}).BudgetState(t.Context(), "ns", "m"); got != want {
			t.Errorf("%q read as %q, want %q", text, got, want)
		}
	}
	if got := (FileBudget{Path: filepath.Join(dir, "missing")}).BudgetState(t.Context(), "ns", "m"); got != releasesteps.BudgetUnknown {
		t.Errorf("a missing file read as %q", got)
	}
}
