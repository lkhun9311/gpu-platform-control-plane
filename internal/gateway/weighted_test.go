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

package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// weightedPair is a stable deployment and a younger candidate of one model, the candidate with the given annotation.
// The fixtures are built here and not taken from another test file, so this file changes only with what it tests.
func weightedPair(annotation string) (stable, candidate *platformv1.InferenceDeployment) {
	one := func(name, uid, image string, created int64) *platformv1.InferenceDeployment {
		d := &platformv1.InferenceDeployment{
			Spec: platformv1.InferenceDeploymentSpec{Model: platformv1.InferenceModel{Name: "model-m"}, Image: image, Port: 8080},
		}
		d.Labels = map[string]string{releasesteps.OwnerLabel: releasesteps.OwnerValue}
		d.Namespace, d.Name, d.UID, d.CreationTimestamp = "vision", name, types.UID(uid), metav1.NewTime(time.Unix(created, 0))
		return d
	}
	stable, candidate = one("m", "uid-stable", "engine:1", 1000), one("m-canary", "uid-canary", "engine:2", 2000)
	if annotation != "" {
		candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: annotation}
	}
	return stable, candidate
}

// weightedClient is a client that holds the given deployments.
func weightedClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	// The request path looks a model's deployments and a tenant's policy up by these indexes, which NewCache installs in production.
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithIndex(&platformv1.InferenceDeployment{}, ModelNameIndex, func(o client.Object) []string {
			return []string{o.(*platformv1.InferenceDeployment).Spec.Model.Name}
		}).
		WithIndex(&platformv1.GPUQuotaPolicy{}, PolicyTenantIndex, PolicyTenantIndexer).Build()
}

// here is the context of a client that is still there.
var here = context.Background()

func shareOf(d *platformv1.InferenceDeployment, weight int, epoch string) string {
	return releasesteps.Share{Weight: weight, Digest: releasesteps.ArtifactDigest(&d.Spec), Epoch: epoch}.String()
}

// refsAt is the two backends as a request sees them with the candidate at weight in epoch.
func refsAt(weight int, epoch string) []*BackendRef {
	stable, candidate := weightedPair("")
	candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(candidate, weight, epoch)}
	return []*BackendRef{backendRefOf(stable), backendRefOf(candidate)}
}

func TestTrafficOfGivesNothingToAWeightItCannotTrust(t *testing.T) {
	_, plain := weightedPair("")
	if got := trafficOf(plain); got != "" || got.Declared() {
		t.Errorf("no annotation = %+v", got)
	}
	_, c := weightedPair("")
	c.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(c, 25, "r1.2")}
	if got := trafficOf(c); !got.Declared() || got.Weight() != 25 || got.Epoch() != "r1.2" {
		t.Errorf("a good annotation = %+v", got)
	}
	// The spec changes after the weight was given: what is served now was never judged.
	c.Spec.Image = "engine:3"
	if got := trafficOf(c); !got.Declared() || got.Weight() != 0 || got.Epoch() != "r1.2" {
		t.Errorf("a weight given to another spec = %+v", got)
	}
	// Only a release may give a weight, and the label is what holds the annotation for it.
	//
	// Mutation that turns this red: read the weight without asking for the label.
	_, own := weightedPair("")
	own.Labels = nil
	own.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(own, 100, "r1.2")}
	if got := trafficOf(own); !got.Declared() || got.Weight() != 0 {
		t.Errorf("a weight nobody but the owner of the deployment gave = %+v", got)
	}
	// A value nothing here wrote is no weight either.
	for _, v := range []trafficShare{"another", "200/e", "-1/e", "x"} {
		if !v.Declared() || v.Weight() != 0 {
			t.Errorf("share %q: declared %v, weight %d", v, v.Declared(), v.Weight())
		}
	}
	// An epoch the driver could not have written is refused with the rest, so nothing but a release's own names becomes a label of the counts.
	for _, v := range []string{"", "50", "abc/x/y", "150/d/e", shareOf(c, 25, "anything"), shareOf(c, 25, "r1.0"), shareOf(c, 25, "r1.2\n"),
		shareOf(c, 25, strings.Repeat("a", 64)+".1")} {
		_, c := weightedPair(v)
		c.Annotations = map[string]string{releasesteps.WeightAnnotation: v}
		if got := trafficOf(c); !got.Declared() || got.Weight() != 0 || got.Epoch() != "" {
			t.Errorf("annotation %q = %+v, want a declared weight of zero in no epoch", v, got)
		}
	}
}

func TestWeightedShareStaysWithinOneRequestPerEpoch(t *testing.T) {
	for _, weight := range []int{1, 10, 25, 33, 50, 99, 100} {
		r := newRouter(DefaultRoutingConfig())
		targets := refsAt(weight, "r1.1")
		picked := 0
		for n := 1; n <= 1000; n++ {
			ordered, dec, ok := r.routeByWeight(targets, "model-m", nil)
			if !ok || len(ordered) != 2 || dec.reason != routeWeighted || dec.backend != ordered[0] {
				t.Fatalf("weight %d: routeByWeight = %v, %+v, %v", weight, ordered, dec, ok)
			}
			if ordered[0].Name == "m-canary" {
				picked++
			}
			// The bound holds after every request and not only at the end, so no window of a step is far off either.
			if exact := float64(n) * float64(weight) / 100; float64(picked) > exact || exact-float64(picked) >= 1 {
				t.Fatalf("weight %d: after %d requests the candidate was picked %d times, want within one below %.2f", weight, n, picked, exact)
			}
			dec.done()
		}
		if got := r.counts(targets[1], "model-m", "r1.1").started; got != uint64(picked) {
			t.Errorf("weight %d: %d picks were counted as started, want %d", weight, got, picked)
		}
		if got := r.counts(targets[0], "model-m", "r1.1").started; got != uint64(1000-picked) {
			t.Errorf("weight %d: the old revision's picks were counted as %d, want %d", weight, got, 1000-picked)
		}
	}
}

func TestANewEpochStartsItsShareAgain(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	// Nine requests at 10 percent leave the candidate one short of its first pick.
	for range 9 {
		if ordered, dec, _ := r.routeByWeight(refsAt(10, "r1.1"), "model-m", nil); ordered[0].Name != "m" {
			t.Fatal("the candidate was picked before its share came up")
		} else {
			dec.done()
		}
	}
	// The next epoch does not inherit that, or its first pick would belong to the old weight.
	ordered, _, _ := r.routeByWeight(refsAt(10, "r1.2"), "model-m", nil)
	if ordered[0].Name != "m" {
		t.Fatal("the first request of a new epoch was picked on the old epoch's credit")
	}
}

func TestABackendAtWeightZeroGetsNoRequestWhileAnotherServes(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	stable, candidate := weightedPair("")
	cases := map[string]string{
		"rolled back":           shareOf(candidate, 0, "r1.4"),
		"unreadable":            "half",
		"given to another spec": "100/0000000000000000/r1.1",
	}
	for name, annotation := range cases {
		candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: annotation}
		for range 50 {
			ordered, dec, ok := r.routeByWeight([]*BackendRef{backendRefOf(stable), backendRefOf(candidate)}, "model-m", nil)
			// Not as a fallback either: the list is what the proxy may try.
			if !ok || len(ordered) != 1 || ordered[0].Name != "m" {
				t.Fatalf("%s: routeByWeight = %v, %v; want the old revision alone", name, ordered, ok)
			}
			dec.done()
		}
	}
	// With nothing else to serve, the weights say nothing and the old ordering stands.
	candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(candidate, 0, "r1.4")}
	if _, _, ok := r.routeByWeight([]*BackendRef{backendRefOf(candidate)}, "model-m", nil); ok {
		t.Error("a lone backend at weight zero was routed by weight")
	}
	if _, _, ok := r.routeByWeight([]*BackendRef{backendRefOf(stable)}, "model-m", nil); ok {
		t.Error("a model with no weight was routed by weight")
	}
	// HoldCap enters a backend as the head only, which a weighted pick would break.
	held := backendRefOf(stable)
	held.Admission = AdmissionHoldCap
	candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(candidate, 50, "r1.1")}
	if _, _, ok := r.routeByWeight([]*BackendRef{held, backendRefOf(candidate)}, "model-m", nil); ok {
		t.Error("weights were applied to a model with a HoldCap backend")
	}
}

func TestAtFullWeightTheOldRevisionStaysAsTheFallback(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	ordered, _, ok := r.routeByWeight(refsAt(100, "r1.3"), "model-m", nil)
	if !ok || len(ordered) != 2 || ordered[0].Name != "m-canary" || ordered[1].Name != "m" {
		t.Fatalf("routeByWeight at 100 = %v, %v", ordered, ok)
	}
}

// pickCandidate routes at full weight in epoch and returns the candidate's tally.
func pickCandidate(t *testing.T, r *router, epoch string) ([]*BackendRef, routingDecision) {
	t.Helper()
	ordered, dec, ok := r.routeByWeight(refsAt(100, epoch), "model-m", nil)
	if !ok || ordered[0].Name != "m-canary" || dec.step == nil {
		t.Fatalf("routeByWeight = %v, %v", ordered, ok)
	}
	return ordered, dec
}

func TestEveryPickIsJudgedOnceAndInTheEpochThatRoutedIt(t *testing.T) {
	gone, leave := context.WithCancel(context.Background())
	leave()
	lost := &atomic.Bool{}
	lost.Store(true)
	ended := map[string]struct {
		run  func(targets []*BackendRef, s *stepTally)
		want stepCounts
	}{
		"answered":                             {func(_ []*BackendRef, s *stepTally) { s.finish(here, nil, http.StatusOK, true, "", false) }, stepCounts{started: 1, ok: 1}},
		"answered with the client's own error": {func(_ []*BackendRef, s *stepTally) { s.finish(here, nil, http.StatusBadRequest, true, "", false) }, stepCounts{started: 1, ok: 1}},
		"answered 503 itself, which no failure callback reports": {func(_ []*BackendRef, s *stepTally) {
			s.finish(here, nil, http.StatusServiceUnavailable, true, "", false)
		}, stepCounts{started: 1, failed: 1}},
		"failed, and the final code is seen again at the end": {func(_ []*BackendRef, s *stepTally) {
			s.failed(here, nil)
			s.finish(here, nil, http.StatusBadGateway, true, "", false)
		}, stepCounts{started: 1, failed: 1}},
		"failed and rescued by the old revision": {func(_ []*BackendRef, s *stepTally) {
			s.failed(here, nil)
			s.finish(here, nil, http.StatusOK, true, "", false)
		}, stepCounts{started: 1, failed: 1}},
		"failed, and the fallback failed as well": {func(_ []*BackendRef, s *stepTally) {
			s.failed(here, nil)
			s.failed(here, nil)
			s.finish(here, nil, http.StatusBadGateway, true, "", false)
		}, stepCounts{started: 1, failed: 1}},
		"cut by the engine after it began": {func(_ []*BackendRef, s *stepTally) { s.finish(here, nil, http.StatusOK, true, cutShortUpstream, false) }, stepCounts{started: 1, failed: 1}},
		"left idle by the engine":          {func(_ []*BackendRef, s *stepTally) { s.finish(here, nil, http.StatusOK, true, cutShortIdle, false) }, stepCounts{started: 1, failed: 1}},
		"left by the client":               {func(_ []*BackendRef, s *stepTally) { s.finish(here, nil, http.StatusOK, true, cutShortClient, false) }, stepCounts{started: 1, unjudged: 1}},
		"cut by the gateway's own lease":   {func(_ []*BackendRef, s *stepTally) { s.finish(here, nil, http.StatusOK, true, cutShortLease, false) }, stepCounts{started: 1, unjudged: 1}},
		"refused by the gateway, not opened": {func(_ []*BackendRef, s *stepTally) {
			s.finish(here, nil, http.StatusServiceUnavailable, true, "", true)
		}, stepCounts{started: 1, unjudged: 1}},
		"never answered and never failed":     {func(_ []*BackendRef, s *stepTally) { s.finish(here, nil, http.StatusOK, false, "", false) }, stepCounts{started: 1, unjudged: 1}},
		"refused in admission, so never sent": {func([]*BackendRef, *stepTally) {}, stepCounts{started: 1, unjudged: 1}},
		"failed because the client left before the headers": {func(_ []*BackendRef, s *stepTally) {
			s.failed(gone, nil)
			s.finish(gone, nil, http.StatusBadGateway, false, "", false)
		}, stepCounts{started: 1, unjudged: 1}},
		"failed because the gateway's lease was lost": {func(_ []*BackendRef, s *stepTally) {
			s.failed(here, lost)
			s.finish(here, nil, http.StatusOK, true, cutShortLease, false)
		}, stepCounts{started: 1, unjudged: 1}},
		"cancelled by the lost lease before the headers, and answered 502 by the gateway": {func(_ []*BackendRef, s *stepTally) {
			s.failed(here, lost)
			s.finish(here, lost, http.StatusBadGateway, true, "", false)
		}, stepCounts{started: 1, unjudged: 1}},
		"failed with the lease still held": {func(_ []*BackendRef, s *stepTally) {
			s.failed(here, &atomic.Bool{})
		}, stepCounts{started: 1, failed: 1}},
		"cut by the engine, and the client left on seeing it": {func(_ []*BackendRef, s *stepTally) {
			s.finish(gone, nil, http.StatusOK, true, cutShortUpstream, false)
		}, stepCounts{started: 1, failed: 1}},
	}
	for name, c := range ended {
		r := newRouter(DefaultRoutingConfig())
		targets, dec := pickCandidate(t, r, "r1.1")
		if got := r.counts(targets[0], "model-m", "r1.1"); got != (stepCounts{started: 1}) {
			t.Fatalf("%s: a pick is %+v before it ends, want it started and open", name, got)
		}
		c.run(targets, dec.step)
		dec.done()
		dec.done()
		if got := r.counts(targets[0], "model-m", "r1.1"); got != c.want {
			t.Errorf("%s: the candidate's counts are %+v, want %+v", name, got, c.want)
		}
		// The fallback's own outcome is nobody's pick.
		if got := r.counts(targets[1], "model-m", "r1.1"); got != (stepCounts{}) {
			t.Errorf("%s: the old revision was credited %+v for a pick of the candidate", name, got)
		}
	}
	var none *stepTally
	none.failed(here, nil)
	none.finish(here, nil, http.StatusOK, true, "", false)
	none.close()
}

func TestALateReplyAndAStaleViewNeverReachAnEpochThatWasLeft(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	targets, slow := pickCandidate(t, r, "r1.1")
	// The step ends while the reply is still streaming.
	_, next := pickCandidate(t, r, "r1.2")
	next.step.finish(here, nil, http.StatusOK, true, "", false)
	next.done()
	// A request that looked at the cache before the new epoch arrived is routed now: it is a pick of the new epoch.
	_, stale := pickCandidate(t, r, "r1.1")
	stale.step.finish(here, nil, http.StatusOK, true, "", false)
	stale.done()
	if got := r.counts(targets[0], "model-m", "r1.1"); got != (stepCounts{started: 1}) {
		t.Fatalf("the closed epoch has %+v, want only its one open pick", got)
	}
	slow.step.finish(here, nil, http.StatusBadGateway, true, "", false)
	slow.done()
	if got := r.counts(targets[0], "model-m", "r1.1"); got != (stepCounts{started: 1, failed: 1}) {
		t.Errorf("the late reply left the closed epoch at %+v, want its failure there", got)
	}
	if got := r.counts(targets[0], "model-m", "r1.2"); got != (stepCounts{started: 2, ok: 2}) {
		t.Errorf("the new epoch has %+v, want both later picks", got)
	}
}

// collected gathers the collector's series as "name{labels} value" lines.
func collected(t *testing.T, c prometheus.Collector) []string {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	c.Collect(ch)
	close(ch)
	var out []string
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		line := m.Desc().String()
		line = line[strings.Index(line, "fqName: \"")+9:]
		line = line[:strings.Index(line, "\"")]
		for _, l := range pb.Label {
			line += " " + l.GetName() + "=" + l.GetValue()
		}
		if pb.Counter != nil {
			line += " " + strconv.FormatFloat(pb.Counter.GetValue(), 'f', -1, 64)
		} else {
			line += " " + strconv.FormatFloat(pb.Gauge.GetValue(), 'f', -1, 64)
		}
		out = append(out, line)
	}
	return out
}

func TestAScrapeLeavesTheEpochBeforeItReportsItsCounts(t *testing.T) {
	stable, candidate := weightedPair("")
	candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(candidate, 100, "r1.1")}
	cl := weightedClient(t, stable, candidate)
	s := &Server{Client: cl}
	c := &releaseStepCollector{reader: cl, router: s.routerFor()}
	targets, dec := pickCandidate(t, s.routerFor(), "r1.1")
	dec.step.finish(here, nil, http.StatusOK, true, "", false)
	dec.done()
	has := func(lines []string, want string) bool {
		return slices.Contains(lines, want)
	}
	lines := collected(t, c)
	for _, want := range []string{
		"gpuaas_gateway_release_step_epoch epoch=r1.1 model=model-m namespace=vision 1",
		"gpuaas_gateway_release_step_picks_total epoch=r1.1 name=m-canary namespace=vision outcome=started uid=uid-canary 1",
		"gpuaas_gateway_release_step_picks_total epoch=r1.1 name=m-canary namespace=vision outcome=ok uid=uid-canary 1",
		"gpuaas_gateway_release_step_picks_total epoch=r1.1 name=m-canary namespace=vision outcome=failed uid=uid-canary 0",
		"gpuaas_gateway_release_step_picks_total epoch=r1.1 name=m-canary namespace=vision outcome=unjudged uid=uid-canary 0",
	} {
		if !has(lines, want) {
			t.Fatalf("the scrape lacks %q:\n%s", want, strings.Join(lines, "\n"))
		}
	}
	// The controller closes the epoch, and no request arrives to show this gateway the new one.
	candidate.Annotations[releasesteps.WeightAnnotation] = shareOf(candidate, 100, "r1.2")
	if err := cl.Update(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	lines = collected(t, c)
	if !has(lines, "gpuaas_gateway_release_step_epoch epoch=r1.2 model=model-m namespace=vision 1") || has(lines, "gpuaas_gateway_release_step_epoch epoch=r1.1 model=model-m namespace=vision 1") {
		t.Fatalf("the scrape did not move on to the epoch in the cache:\n%s", strings.Join(lines, "\n"))
	}
	// What the scrape said holds from then on: a pick that still carries the old epoch is not added to it.
	_, stale := pickCandidate(t, s.routerFor(), "r1.1")
	stale.done()
	if got := s.routerFor().counts(targets[0], "model-m", "r1.1"); got != (stepCounts{started: 1, ok: 1}) {
		t.Errorf("after the scrape reported the epoch left it has %+v", got)
	}
	// The release is over and its annotation gone: the counts go with it.
	delete(candidate.Annotations, releasesteps.WeightAnnotation)
	if err := cl.Update(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	if lines = collected(t, c); len(lines) != 0 {
		t.Errorf("a model with no weight still reports:\n%s", strings.Join(lines, "\n"))
	}
}

func TestOldEpochsAreForgottenOldestFirst(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	var first []*BackendRef
	for i := range keptEpochs + 3 {
		targets, dec := pickCandidate(t, r, "r1."+strconv.Itoa(i+1))
		dec.done()
		if i == 0 {
			first = targets
		}
	}
	if got := r.counts(first[0], "model-m", "r1.1"); got != (stepCounts{}) {
		t.Errorf("the oldest epoch is still kept: %+v", got)
	}
	if got := r.counts(first[0], "model-m", "r1.4"); got.started != 1 {
		t.Errorf("an epoch within the bound was forgotten: %+v", got)
	}
	if len(r.steps) > keptEpochs+1 {
		t.Errorf("%d epochs are kept, want at most %d", len(r.steps), keptEpochs+1)
	}
}

func TestAWeightStepDoesNotEndAnAdmittedRequestAndARollbackDoes(t *testing.T) {
	stable, candidate := weightedPair("")
	candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(candidate, 10, "r1.1")}
	cl := weightedClient(t, stable, candidate)
	s := &Server{Client: cl}
	held := backendRefOf(candidate)
	set := func(weight int, epoch string) {
		t.Helper()
		var now platformv1.InferenceDeployment
		if err := cl.Get(t.Context(), types.NamespacedName{Namespace: candidate.Namespace, Name: candidate.Name}, &now); err != nil {
			t.Fatal(err)
		}
		now.Annotations[releasesteps.WeightAnnotation] = shareOf(candidate, weight, epoch)
		if err := cl.Update(t.Context(), &now); err != nil {
			t.Fatal(err)
		}
	}
	set(50, "r1.3")
	if err := s.unchanged(t.Context(), held); err != nil {
		t.Errorf("the next weight ended a request admitted to the candidate: %v", err)
	}
	set(0, "r1.4")
	if err := s.unchanged(t.Context(), held); err == nil {
		t.Error("a request admitted to the candidate may still be sent after the rollback")
	}
}

// The whole request path, so the three lines of the handler that report a pick's outcome are held by a test.
// Mutation that turns it red: remove routed.step.failed or routed.step.finish from server.go.
func TestTheRequestPathReportsEachPickOnce(t *testing.T) {
	answer := http.StatusOK
	release := make(chan struct{})
	engine := func(status *int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Status zero is an engine that never answers.
			if *status == 0 {
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(*status)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"x"}}]}`))
		}))
	}
	fine := http.StatusOK
	old, canary := engine(&fine), engine(&answer)
	defer old.Close()
	stable, candidate := weightedPair("")
	stable.Namespace, candidate.Namespace = testTenantNS, testTenantNS
	stable.Spec.Model.Name, candidate.Spec.Model.Name = testModel, testModel
	candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(candidate, 100, "r1.1")}
	secret := &corev1.Secret{Data: map[string][]byte{testKey: []byte(testTenant)}}
	secret.Name, secret.Namespace = testSecret, testGatewayNS
	policy := &platformv1.GPUQuotaPolicy{Spec: platformv1.GPUQuotaPolicySpec{Tenant: testTenant, TargetNamespace: testTenantNS}}
	policy.Name = "vision-policy"
	s := &Server{Client: weightedClient(t, secret, policy, stable, candidate), Namespace: testGatewayNS, APIKeySecret: testSecret, buckets: newBucketRegistry()}
	at := func(d *platformv1.InferenceDeployment, srv *httptest.Server) *BackendRef {
		ref := backendRefOf(d)
		ref.URL, _ = url.Parse(srv.URL)
		return ref
	}
	// Only the addresses are swapped, for ones this process can reach; the weights are read as in production.
	s.refsOverride = func(string) []*BackendRef { return []*BackendRef{at(stable, old), at(candidate, canary)} }
	s.markReady()
	caller := context.Background()
	send := func() int {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+testModel+`","messages":[{"role":"user","content":"hello"}]}`))
		r = r.WithContext(caller)
		r.Header.Set("Authorization", "Bearer "+testKey)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		return rr.Code
	}
	counts := func(d *platformv1.InferenceDeployment, epoch string) stepCounts {
		return s.routerFor().counts(backendRefOf(d), testModel, epoch)
	}
	if code := send(); code != http.StatusOK || counts(candidate, "r1.1") != (stepCounts{started: 1, ok: 1}) {
		t.Fatalf("an answered pick: client got %d, counts %+v", code, counts(candidate, "r1.1"))
	}
	// The candidate's own 503 reaches the client as its answer, and no failure callback fires for it.
	answer = http.StatusServiceUnavailable
	if code := send(); code != http.StatusServiceUnavailable || counts(candidate, "r1.1") != (stepCounts{started: 2, ok: 1, failed: 1}) {
		t.Fatalf("a 503 from the candidate: client got %d, counts %+v", code, counts(candidate, "r1.1"))
	}
	// The client gives up while the candidate has not answered: the attempt fails, and that is no finding about the candidate.
	answer = 0
	var leave context.CancelFunc
	caller, leave = context.WithTimeout(context.Background(), 100*time.Millisecond)
	send()
	leave()
	caller = context.Background()
	if got := counts(candidate, "r1.1"); got != (stepCounts{started: 3, ok: 1, failed: 1, unjudged: 1}) {
		t.Fatalf("a client that left: counts %+v", got)
	}
	// The candidate refuses the connection and the old revision answers: the client is served and the candidate failed, once.
	close(release)
	canary.Close()
	if code := send(); code != http.StatusOK || counts(candidate, "r1.1") != (stepCounts{started: 4, ok: 1, failed: 2, unjudged: 1}) {
		t.Fatalf("a rescued pick: client got %d, counts %+v", code, counts(candidate, "r1.1"))
	}
	if got := counts(stable, "r1.1"); got != (stepCounts{}) {
		t.Fatalf("the rescue was credited to the old revision as a pick: %+v", got)
	}
	// The cache moves on to the next epoch while a request still holds the candidates it read before.
	// It is routed by what the cache says under the lock, so the old epoch is not opened again.
	weight := func(w int, epoch string) {
		t.Helper()
		var now platformv1.InferenceDeployment
		if err := s.Client.Get(t.Context(), types.NamespacedName{Namespace: candidate.Namespace, Name: candidate.Name}, &now); err != nil {
			t.Fatal(err)
		}
		now.Annotations[releasesteps.WeightAnnotation] = shareOf(candidate, w, epoch)
		if err := s.Client.Update(t.Context(), &now); err != nil {
			t.Fatal(err)
		}
	}
	weight(0, "r1.2")
	before := counts(candidate, "r1.1")
	if code := send(); code != http.StatusOK || counts(candidate, "r1.1") != before || counts(stable, "r1.2") != (stepCounts{started: 1, ok: 1}) {
		t.Fatalf("a request with a view from before the rollback: client got %d, candidate %+v, old revision in the new epoch %+v", code, counts(candidate, "r1.1"), counts(stable, "r1.2"))
	}
	if got := counts(stable, "r1.1"); got != (stepCounts{}) {
		t.Fatalf("the epoch that was left was opened again: %+v", got)
	}
	// Rolled back: the old revision is picked and the candidate is not tried.
	candidate.Annotations[releasesteps.WeightAnnotation] = shareOf(candidate, 0, "r1.2")
	if code := send(); code != http.StatusOK || counts(stable, "r1.2") != (stepCounts{started: 2, ok: 2}) || counts(candidate, "r1.2") != (stepCounts{}) {
		t.Fatalf("after the rollback: client got %d, old revision %+v, candidate %+v", code, counts(stable, "r1.2"), counts(candidate, "r1.2"))
	}
}

// A request that looked at the cache at 10 percent is routed after the model moved on to 100 percent.
// It is a pick of the new epoch, so it is made at the new weight, or that epoch's share would be off by it.
func TestAStaleViewIsPickedAtTheCurrentWeight(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	stale := refsAt(10, "r1.1")
	if _, dec, _ := r.routeByWeight(stale, "model-m", nil); dec.step == nil {
		t.Fatal("not routed by weight")
	}
	if _, dec, _ := r.routeByWeight(refsAt(100, "r1.2"), "model-m", nil); dec.backend.Name != "m-canary" {
		t.Fatal("the candidate was not picked at full weight")
	}
	ordered, _, _ := r.routeByWeight(stale, "model-m", nil)
	if ordered[0].Name != "m-canary" {
		t.Fatalf("a stale view was picked at the weight it saw: %s", ordered[0].Name)
	}
	if got := r.counts(stale[1], "model-m", "r1.2"); got.started != 2 {
		t.Errorf("the new epoch has %+v, want both picks", got)
	}
}

// The counts of an old epoch are dropped long before its name is, so a request that still carries it cannot open it again.
func TestAnEpochWhoseCountsWereDroppedStaysLeft(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	first := refsAt(100, "r0.1")
	if _, dec, _ := r.routeByWeight(first, "model-m", nil); dec.step == nil {
		t.Fatal("not routed by weight")
	}
	for i := range keptEpochs + 5 {
		r.routeByWeight(refsAt(100, "r1."+strconv.Itoa(i+1)), "model-m", nil)
	}
	last := "r1." + strconv.Itoa(keptEpochs+5)
	r.routeByWeight(first, "model-m", nil)
	if got := r.counts(first[1], "model-m", "r0.1"); got != (stepCounts{}) {
		t.Errorf("the dropped epoch was opened again: %+v", got)
	}
	if got := r.counts(first[1], "model-m", last); got.started != 2 {
		t.Errorf("the current epoch has %+v, want the late pick too", got)
	}
}

// lockCheckingReader notes whether the router's lock is held while it lists.
type lockCheckingReader struct {
	client.Reader
	r        *router
	unlocked bool
}

func (c *lockCheckingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if c.r.mu.TryLock() {
		c.unlocked = true
		c.r.mu.Unlock()
	}
	return c.Reader.List(ctx, list, opts...)
}

// A list read before the lock could be from before a release began, and the scrape would then drop counts that requests added meanwhile.
func TestAScrapeListsUnderTheRoutersLock(t *testing.T) {
	stable, candidate := weightedPair("")
	r := newRouter(DefaultRoutingConfig())
	reader := &lockCheckingReader{Reader: weightedClient(t, stable, candidate), r: r}
	collected(t, &releaseStepCollector{reader: reader, router: r})
	if reader.unlocked {
		t.Error("the scrape listed the deployments without holding the router's lock")
	}
}

// A gateway learns of the new epoch first, from a scrape or another request, and then routes a request that read the old one.
// With a look at the cache under the lock the old epoch is not taken for a new one, although this process never saw it.
func TestAnEpochTheProcessNeverSawIsNotTakenForANewOne(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	if _, dec, _ := r.routeByWeight(refsAt(100, "r1.2"), "model-m", nil); dec.step == nil {
		t.Fatal("not routed by weight")
	}
	old := refsAt(10, "r1.1")
	cache := func() (stepView, bool) { return stepView{epoch: "r1.2", weights: weightsOf(refsAt(100, "r1.2"))}, true }
	ordered, _, _ := r.routeByWeight(old, "model-m", cache)
	if ordered[0].Name != "m-canary" {
		t.Errorf("picked %s by the weight of the old view", ordered[0].Name)
	}
	if got := r.counts(old[1], "model-m", "r1.1"); got != (stepCounts{}) {
		t.Errorf("the older epoch was opened: %+v", got)
	}
	if got := r.counts(old[1], "model-m", "r1.2"); got.started != 2 {
		t.Errorf("the current epoch has %+v, want both picks", got)
	}
	// The weighted backend is gone by now: the view is of the past and moves nothing on.
	gone := func() (stepView, bool) { return stepView{}, false }
	r.routeByWeight(old, "model-m", gone)
	for _, b := range old {
		if got := r.counts(b, "model-m", "r1.1"); got != (stepCounts{}) {
			t.Errorf("a view whose backend is gone opened its epoch for %s: %+v", b.Name, got)
		}
	}
}

// A deployment deleted and made again under its name is another object, and its weight is not the one this request was given.
func TestTheWeightOfALaterObjectOfTheSameNameIsNotTaken(t *testing.T) {
	stable, candidate := weightedPair("")
	candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(candidate, 100, "r2.1")}
	s := &Server{Client: weightedClient(t, stable, candidate)}
	read := backendRefOf(candidate)
	if view, ok := s.weightsNow(t.Context(), []*BackendRef{backendRefOf(stable), read}); !ok || view.epoch != "r2.1" || view.weights[routeKey(read)] != 100 {
		t.Fatalf("the same object: %+v, %v", view, ok)
	}
	earlier := *read
	earlier.UID = "uid-of-the-object-before"
	if view, ok := s.weightsNow(t.Context(), []*BackendRef{backendRefOf(stable), &earlier}); ok {
		t.Errorf("took the weight of a later object: %+v", view)
	}
}

// The reader of a release's evidence parses what this process serves, so the two are held to each other here.
func TestTheStepCountsAreReadBackByTheEvidenceReader(t *testing.T) {
	stable, candidate := weightedPair("")
	candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(candidate, 100, "r1.1")}
	cl := weightedClient(t, stable, candidate)
	s := &Server{Client: cl}
	for i := range 5 {
		_, dec := pickCandidate(t, s.routerFor(), "r1.1")
		switch i {
		case 0:
			dec.step.finish(here, nil, http.StatusBadGateway, true, "", false)
		case 1:
		default:
			dec.step.finish(here, nil, http.StatusOK, true, "", false)
		}
		if i != 1 {
			dec.done()
		}
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(&releaseStepCollector{reader: cl, router: s.routerFor()},
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: releasesteps.SeriesProcessStart}, func() float64 { return 1798498800.25 }))
	scrape := func() releasesteps.ProcessCounts {
		t.Helper()
		rec := httptest.NewRecorder()
		promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		p, err := releasesteps.ParseStepScrape(rec.Body)
		if err != nil {
			t.Fatalf("the reader refuses the gateway's own scrape: %v\n%s", err, rec.Body.String())
		}
		return p
	}
	p := scrape()
	key := releasesteps.PickKey{Namespace: candidate.Namespace, UID: string(candidate.UID), Epoch: "r1.1"}
	if got := p.Picks[key]; got != (releasesteps.PickCounts{Started: 5, OK: 3, Failed: 1}) || !slices.Equal(p.Current[releasesteps.ModelKey{Namespace: candidate.Namespace, Model: candidate.Spec.Model.Name}], []string{"r1.1"}) ||
		p.StartText != "1798498800.25" {
		t.Fatalf("read back %+v", p)
	}
	// The same series is what the process start is registered under in the gateway binary.
	if releasesteps.SeriesProcessStart != usage.SeriesProcessStart {
		t.Errorf("the reader looks for %s and the gateway registers %s", releasesteps.SeriesProcessStart, usage.SeriesProcessStart)
	}
	candidate.Annotations[releasesteps.WeightAnnotation] = shareOf(candidate, 100, "r1.2")
	if err := cl.Update(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	if p = scrape(); !slices.Equal(p.Current[releasesteps.ModelKey{Namespace: candidate.Namespace, Model: candidate.Spec.Model.Name}], []string{"r1.2"}) || p.Picks[key].Started != 5 {
		t.Errorf("after the epoch was closed: %+v", p)
	}
}

// The served revision check names a weight of zero only where the weights are applied, which routeByWeight decides.
func TestSentNothingFollowsTheWeightedPick(t *testing.T) {
	for _, weight := range []int{0, 30} {
		refs := refsAt(weight, "r1.1")
		ordered, _, weighted := newRouter(DefaultRoutingConfig()).routeByWeight(refs, "model-m", nil)
		reached := slices.ContainsFunc(ordered, func(b *BackendRef) bool { return b.Name == refs[1].Name })
		if got := sentNothing(refs, refs[1]); got != (weighted && !reached) {
			t.Errorf("weight %d: sentNothing = %v, and the pick reaches the candidate = %v", weight, got, reached)
		}
		if sentNothing(refs, refs[0]) {
			t.Errorf("weight %d: the old revision, which declares nothing, is said to get nothing", weight)
		}
	}
	// With a HoldCap backend, or nothing else to serve, the weights are set aside and the old ordering reaches the candidate.
	held := refsAt(0, "r1.1")
	held[0].Admission = AdmissionHoldCap
	alone := refsAt(0, "r1.1")[1:]
	for name, refs := range map[string][]*BackendRef{"a HoldCap backend": held, "nothing else to serve": alone} {
		if _, _, weighted := newRouter(DefaultRoutingConfig()).routeByWeight(refs, "model-m", nil); weighted {
			t.Fatalf("%s: routed by weight", name)
		}
		if sentNothing(refs, refs[len(refs)-1]) {
			t.Errorf("%s: the candidate is said to get nothing", name)
		}
	}
}

// The served revision check answers for whatever the weights can send a request to, whichever backend its own picker serves.
//
// Mutation that turns this red: apply the old ordering to a model that is routed by weight.
func TestTheCheckReachesWhatTheWeightsReach(t *testing.T) {
	names := func(refs []*BackendRef) (out []string) {
		for _, r := range refs {
			out = append(out, r.Name)
		}
		return out
	}
	s := &Server{}
	for _, weight := range []int{1, 10, 50, 99, 100} {
		for mask := range 16 {
			refs := refsAt(weight, "r1.1")
			third := *refs[0]
			third.Name, third.UID = "m-third", "uid-third"
			if mask&8 != 0 {
				refs = append(refs, &third)
			}
			// The policies differ, so the old ordering has none.
			refs[1].Routing = platformv1.RoutingPolicyPrefixAffinity
			for i, r := range refs {
				if mask&(1<<i) != 0 {
					r.Delegation = delegationInForce
				}
			}
			reached := map[string]bool{}
			router := newRouter(DefaultRoutingConfig())
			for range 200 {
				ordered, dec, ok := router.routeByWeight(refs, "model-m", nil)
				if !ok {
					t.Fatalf("weight %d: not routed by weight", weight)
				}
				for _, name := range names(reachableTargets(ordered)) {
					reached[name] = true
				}
				dec.done()
			}
			for _, name := range names(refs) {
				if reached[name] && !s.requestsReach(refs, name) {
					t.Errorf("weight %d, delegated %04b: requests reach %s and the check does not", weight, mask, name)
				}
				// At 100 the rest gets nothing and the old revision is asked all the same, because a rollback needs its answer.
				if !reached[name] && weight < 100 && s.requestsReach(refs, name) {
					t.Errorf("weight %d, delegated %04b: the check vouches for %s, which no request reaches", weight, mask, name)
				}
			}
		}
	}
	// A candidate at zero is asked before it is given a weight.
	refs := refsAt(0, "r1.1")
	refs[1].Delegation = delegationInForce
	if !s.requestsReach(refs, refs[1].Name) {
		t.Error("the check does not reach the candidate at zero")
	}
}

// Mutation that turns this red: count a pick whose weight names no epoch.
func TestAWeightThatCannotBeReadIsCountedInNoEpoch(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	stable, candidate := weightedPair("")
	candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: "ten percent"}
	ordered, dec, ok := r.routeByWeight([]*BackendRef{backendRefOf(stable), backendRefOf(candidate)}, "model-m", nil)
	if !ok || len(ordered) != 1 || ordered[0].Name != stable.Name {
		t.Fatalf("routeByWeight = %v, %v, want the old revision alone", ordered, ok)
	}
	dec.step.failed(context.Background(), nil)
	dec.step.finish(context.Background(), nil, http.StatusOK, true, "", false)
	dec.done()
	if len(r.steps) != 0 {
		t.Fatalf("counts = %v, want none, because a reader refuses a scrape that holds a count of no epoch", r.steps)
	}
}

// Mutation that turns this red: build the list that comes back from the weights the candidates were read with.
func TestABackendRolledBackSinceTheReadIsNoFallback(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	targets := refsAt(50, "r1.1")
	now := stepView{epoch: "r1.2", weights: weightsOf(refsAt(0, "r1.2"))}
	for range 3 {
		ordered, dec, ok := r.routeByWeight(targets, "model-m", func() (stepView, bool) { return now, true })
		if !ok || len(ordered) != 1 || ordered[0].Name != "m" {
			t.Fatalf("routeByWeight = %v, %v, want the old revision alone", ordered, ok)
		}
		dec.done()
	}
	// With the candidate alone there is nowhere else to send a request, so the weights are set aside as before.
	if _, _, ok := r.routeByWeight(targets[1:], "model-m", func() (stepView, bool) { return now, true }); ok {
		t.Fatal("a rollback with nothing else to serve left the request without the old ordering")
	}
}

// unmarked is a third deployment of the model that was never handed over to a release, older than the other two.
// Whoever may edit it can write the weight annotation, so it carries one that names an epoch far ahead.
func unmarked(weight int, epoch string) *platformv1.InferenceDeployment {
	own, _ := weightedPair("")
	own.Name, own.UID, own.CreationTimestamp, own.Labels = "m-own", "uid-own", metav1.NewTime(time.Unix(500, 0)), nil
	own.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(own, weight, epoch)}
	return own
}

// A cohort is closed by the epoch the gateway credits, so an epoch anybody could write would close it early or open another.
//
// Mutation that turns this red: let any backend that declares a weight choose the epoch, released or not.
func TestAnAnnotationNoReleaseGaveChoosesNeitherThePolicyNorTheEpoch(t *testing.T) {
	own := unmarked(100, "r1.9")
	if got := trafficOf(own); !got.Declared() || got.Released() || got.Weight() != 0 || got.Epoch() != "" {
		t.Errorf("an annotation on a deployment no release owns = %q", got)
	}
	stable, candidate := weightedPair("")
	candidate.Annotations = map[string]string{releasesteps.WeightAnnotation: shareOf(candidate, 30, "r1.2")}
	all := []*BackendRef{backendRefOf(own), backendRefOf(stable), backendRefOf(candidate)}
	r := newRouter(DefaultRoutingConfig())
	for range 20 {
		ordered, dec, ok := r.routeByWeight(all, "model-m", nil)
		if !ok || dec.step == nil || dec.step.key.epoch != "r1.2" {
			t.Fatalf("beside a release: weighted %v, pick %+v, want a pick counted in the release's epoch", ok, dec.step)
		}
		// Its weight stays zero while a release routes the model.
		if slices.ContainsFunc(ordered, func(b *BackendRef) bool { return b.Name == own.Name }) {
			t.Fatalf("the deployment no release owns is among %v", ordered)
		}
		dec.done()
	}
	if set := r.sets["vision/model-m"]; set.current != "r1.2" || len(set.left) != 0 {
		t.Errorf("the router credits %q and left %v, want the release's epoch alone", set.current, set.left)
	}
	if !sentNothing(all, all[0]) {
		t.Error("beside a release the deployment is not said to get nothing")
	}
	// Without a release the model is routed as if the annotation were not there.
	alone := all[:2]
	if _, _, ok := newRouter(DefaultRoutingConfig()).routeByWeight(alone, "model-m", nil); ok {
		t.Error("a model with no release was routed by weight")
	}
	if sentNothing(alone, alone[0]) {
		t.Error("with no release the deployment is said to get nothing, though the old ordering reaches it")
	}
	// A request that was admitted keeps what it depends on, which is not what a release gave.
	if got := asGranted(*all[0]).Traffic; got.Released() {
		t.Errorf("as granted the share reads as a release's: %q", got)
	}

	// The scrape and the second look of a request read the epoch the same way.
	cl := weightedClient(t, own, stable, candidate)
	s := &Server{Client: cl}
	lines := collected(t, &releaseStepCollector{reader: cl, router: s.routerFor()})
	if !slices.Equal(lines, []string{"gpuaas_gateway_release_step_epoch epoch=r1.2 model=model-m namespace=vision 1"}) {
		t.Errorf("the scrape reports:\n%s", strings.Join(lines, "\n"))
	}
	if view, ok := s.weightsNow(t.Context(), all); !ok || view.epoch != "r1.2" || view.weights[routeKey(all[0])] != 0 || view.weights[routeKey(all[2])] != 30 {
		t.Errorf("the second look: %+v, %v", view, ok)
	}
	if view, ok := s.weightsNow(t.Context(), alone); ok {
		t.Errorf("the second look with no release: %+v", view)
	}
	bare := weightedClient(t, own, stable)
	if lines := collected(t, &releaseStepCollector{reader: bare, router: (&Server{Client: bare}).routerFor()}); len(lines) != 0 {
		t.Errorf("a model with no release reports:\n%s", strings.Join(lines, "\n"))
	}
}

// The shared store refuses a policy that one process keeps for itself, and a release by weight asks no such policy.
//
// Mutation that turns the first half red: let singleGatewayFeature ignore the weights.
// Mutation that turns the last half red: let route fall back to the policy under the shared store.
func TestAReleaseByWeightRunsBesideAPolicyTheSharedStoreRefuses(t *testing.T) {
	body := func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(`{"prompt":"x"}`)), nil }
	for _, policy := range []string{platformv1.RoutingPolicyPrefixAffinity, platformv1.RoutingPolicyPendingPrefill} {
		s := &Server{sharedStore: true, Client: weightedClient(t)}
		pair := func(weight int) []*BackendRef {
			refs := refsAt(weight, "r1.1")
			refs[0].Routing, refs[1].Routing = policy, policy
			return refs
		}
		for _, weight := range []int{0, 50, 100} {
			refs := pair(weight)
			if f := s.singleGatewayFeature(refs); f != "" {
				t.Errorf("%s at weight %d: refused for %s, which no request uses", policy, weight, f)
			}
			if !s.requestsReach(refs, refs[1].Name) {
				t.Errorf("%s at weight %d: the check does not reach the candidate", policy, weight)
			}
		}
		// Without a release the policy chooses, and with a HoldCap backend the weights are not asked.
		plain := pair(50)
		plain[1].Traffic = plain[0].Traffic
		held := pair(50)
		held[1].Admission = AdmissionHoldCap
		alone := pair(0)[1:]
		for name, refs := range map[string][]*BackendRef{"no release": plain, "HoldCap in the set": held, "the candidate alone at zero": alone} {
			want := routingPolicyFor(refs) != ""
			if got := s.singleGatewayFeature(refs) != ""; got != want {
				t.Errorf("%s, %s: refused = %v, want %v", policy, name, got, want)
			}
		}
		// The weights went to zero after the request was let in, so nothing is left to serve by weight.
		ordered, dec := s.route(context.Background(), httptest.NewRecorder(), alone, "a", "model-m", 1, body)
		dec.done()
		if len(ordered) != 1 || dec.policy != "" {
			t.Errorf("%s: the request went through the policy's index under the shared store", policy)
		}
	}
}
