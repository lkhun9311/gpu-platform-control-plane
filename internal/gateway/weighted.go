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
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
)

const (
	// routingWeighted is the policy and the reason a weighted pick reports.
	routingWeighted = "Weighted"
	routeWeighted   = "weighted"
	// keptEpochs is how many epochs a model's counts are kept for after it left them.
	// A release reads the epoch it closed and the one it is in, so a handful is enough, and the bound keeps a long release from growing the map.
	keptEpochs = 8
	// rememberedEpochs is how many epochs a model is known to have left, which is far more than it keeps counts for.
	// A name costs a few bytes, and forgetting one would let a request that still carries it open that epoch again.
	rememberedEpochs = 512
)

// unreleasedShare is the share of a backend that carries the weight annotation without the release owner's label.
// It reads as a weight of zero in no epoch, because it has no percent and no epoch to read.
const unreleasedShare trafficShare = "unreleased"

// trafficShare is the weight a backend declares, as the gateway applies it: "" for none, else "<percent>/<epoch>".
//
// It is one string so that a BackendRef stays comparable field by field, which the grant relies on.
// The percent is zero whenever the annotation cannot be trusted, and the epoch names the cohort a pick made under this value belongs to.
type trafficShare string

// declaredShare is the share of a backend that carries the weight annotation.
func declaredShare(weight int, epoch string) trafficShare {
	return trafficShare(strconv.Itoa(weight) + "/" + epoch)
}

// Declared says the backend carries the weight annotation, readable or not.
func (t trafficShare) Declared() bool { return t != "" }

// Released says the annotation is on a deployment that was handed over to a release, so nobody but a release wrote it.
// Only such a share may say that the model is routed by weight, and in which epoch.
func (t trafficShare) Released() bool { return t != "" && t != unreleasedShare }

// Weight is the percent of the model's requests the backend is picked for.
// A value this package did not write is zero, like everything else that cannot be trusted.
func (t trafficShare) Weight() int {
	w, _, _ := strings.Cut(string(t), "/")
	n, err := strconv.Atoi(w)
	if err != nil || n < 0 || n > 100 {
		return 0
	}
	return n
}

// Epoch names the cohort.
func (t trafficShare) Epoch() string {
	_, e, _ := strings.Cut(string(t), "/")
	return e
}

// trafficOf reads the weight annotation.
//
// A value that cannot be read is a weight of zero, so a mistake takes traffic away from a candidate and never gives it any.
// So is a value given to another spec: the weight was earned by what the deployment served when it was judged.
// So is one on a deployment without the release owner's label, because only a release may give a weight.
// Nothing else of that one is read: whoever may edit the deployment wrote it, and an epoch from there would close a release's cohort or open another.
func trafficOf(d *platformv1.InferenceDeployment) trafficShare {
	v, ok := d.Annotations[releasesteps.WeightAnnotation]
	if !ok {
		return ""
	}
	if d.Labels[releasesteps.OwnerLabel] != releasesteps.OwnerValue {
		return unreleasedShare
	}
	sh, ok := releasesteps.ParseShare(v)
	if !ok {
		return declaredShare(0, "")
	}
	if sh.Digest != releasesteps.ArtifactDigest(&d.Spec) {
		return declaredShare(0, sh.Epoch)
	}
	return declaredShare(sh.Weight, sh.Epoch)
}

// asGranted keeps of the traffic share only what a request already admitted depends on: whether the backend may be picked at all.
//
// A step from one weight to the next would otherwise end every request waiting for the candidate.
// A weight that goes to zero still ends them, because that is a rollback and the candidate is to get nothing more.
func asGranted(b BackendRef) BackendRef {
	// A share no release gave says the same at every weight, so there is nothing to take off it.
	if b.Traffic.Released() {
		b.Traffic = declaredShare(min(b.Traffic.Weight(), 1), "")
	}
	return b
}

// The refusal the served revision check gives for a deployment the weights send nothing to.
const (
	codeWeightZero    = "traffic_weight_zero"
	weightZeroMessage = "the deployment declares a traffic weight of zero, so no request is sent to it while another deployment of the model serves"
)

// sentNothing reports whether the weights keep every request from b while its model has these backends.
// It follows routeByWeight: a HoldCap backend sets the weights aside, and so does a model with nothing else to serve or with no release.
func sentNothing(refs []*BackendRef, b *BackendRef) bool {
	if !b.Traffic.Declared() || b.Traffic.Weight() > 0 {
		return false
	}
	another, released := false, b.Traffic.Released()
	for _, r := range refs {
		if r.Admission == AdmissionHoldCap {
			return false
		}
		released = released || r.Traffic.Released()
		// b is not one of these itself, because it declares a weight of zero.
		if !r.Traffic.Declared() || r.Traffic.Weight() > 0 {
			another = true
		}
	}
	return another && released
}

// stepKey names the picks of one backend in one epoch.
type stepKey struct {
	set, namespace, name string
	uid                  types.UID
	epoch                string
}

// stepCounts is how the picks of one backend in one epoch went.
type stepCounts struct{ started, ok, failed, unjudged uint64 }

// weightedSet is what the router remembers of one model that has a weighted backend.
type weightedSet struct {
	// current is the epoch picks are credited to, once known is set.
	current string
	known   bool
	// left lists the epochs this process credits no more, oldest first.
	left []string
	// credit is each weighted backend's share not yet picked, in percent of one request.
	credit map[string]int
	// weights is each weighted backend's percent in the current epoch.
	// A pick whose view is of an epoch already left is made by these, so the share of the current epoch holds for it too.
	weights map[string]int
}

// stepTally follows one pick to its outcome.
// Every method does nothing on a nil tally, which is what a request routed without weights has.
type stepTally struct {
	r      *router
	key    stepKey
	judged bool
	once   sync.Once
}

// creditEpoch returns the set a pick is made in when its view of the cache names seen and gives the weights.
//
// An epoch that was left is never credited again, so the counts of a closed cohort only settle.
// A pick that still carries one saw the cache before the change, and is a pick of the epoch that followed, at that epoch's weights.
// The caller holds the lock.
func (r *router) creditEpoch(key string, seen string, weights map[string]int) *weightedSet {
	set := r.sets[key]
	if set == nil {
		set = &weightedSet{}
		r.sets[key] = set
	}
	switch {
	case !set.known:
		set.current, set.known, set.credit, set.weights = seen, true, map[string]int{}, weights
	case seen == set.current:
		// The same epoch is the same weights for the driver, which never changes one without the other.
		// Whoever else writes a weight inside an epoch is followed, because the annotation is what the owner sees.
		set.weights = weights
	case slices.Contains(set.left, seen):
	default:
		set.left = append(set.left, set.current)
		if n := len(set.left); n > keptEpochs {
			r.forget(key, set.left[n-keptEpochs-1])
		}
		if len(set.left) > rememberedEpochs {
			set.left = set.left[1:]
		}
		// The share starts again with the epoch, so each cohort holds its weight by itself.
		set.current, set.credit, set.weights = seen, map[string]int{}, weights
	}
	return set
}

// weightsOf is the percent of each backend that declares one.
func weightsOf(targets []*BackendRef) map[string]int {
	out := map[string]int{}
	for _, t := range targets {
		if t.Traffic.Declared() {
			out[routeKey(t)] = t.Traffic.Weight()
		}
	}
	return out
}

// weightedHeads is the backends routeByWeight can put first for these candidates, and all those it leaves in the list.
// Both are empty where it does not route by weight.
func weightedHeads(targets []*BackendRef) (heads, serving []*BackendRef) {
	if !slices.ContainsFunc(targets, func(t *BackendRef) bool { return t.Traffic.Released() }) ||
		slices.ContainsFunc(targets, func(t *BackendRef) bool { return t.Admission == AdmissionHoldCap }) {
		return nil, nil
	}
	rest := false
	for _, t := range targets {
		switch {
		case !t.Traffic.Declared():
			serving = append(serving, t)
			if !rest {
				rest, heads = true, append(heads, t)
			}
		case t.Traffic.Weight() > 0:
			serving, heads = append(serving, t), append(heads, t)
		}
	}
	return heads, serving
}

// forget drops the counts of one epoch of a set, or of all of them when epoch is nil; the caller holds the lock.
func (r *router) forget(key string, epoch ...string) {
	for k := range r.steps {
		if k.set == key && (len(epoch) == 0 || k.epoch == epoch[0]) {
			delete(r.steps, k)
		}
	}
}

// countsOf returns the counts of one backend in one epoch, made on first use; the caller holds the lock.
func (r *router) countsOf(k stepKey) *stepCounts {
	c := r.steps[k]
	if c == nil {
		c = &stepCounts{}
		r.steps[k] = c
	}
	return c
}

// stepView is the epoch and the weights of a model at one look.
type stepView struct {
	epoch   string
	weights map[string]int
}

// routeByWeight picks by the declared weights, and reports false when the candidates declare none it can apply.
//
// A backend that declares a weight is picked for that percent of the requests, and those that declare none take the rest in their order.
// A backend at zero is left out of what comes back, so it is not tried as a fallback either.
// The pick is counted as started here, under the lock that chose it and before admission, so a request that waits is already in its epoch.
//
// fresh looks at the cache again, under the lock.
// The candidates were read before the lock, so two requests can arrive here in the other order than they read, and the older view would then pass for a new epoch.
// Looks taken under the lock follow the cache, which only moves forward, so the epochs are met in the order they were written.
// Nil takes the candidates' own view, which is what a caller with nothing newer has.
func (r *router) routeByWeight(targets []*BackendRef, model string, fresh func() (stepView, bool)) ([]*BackendRef, routingDecision, bool) {
	// A weight no release gave does not make the model a weighted one, and its backend is not asked for the epoch.
	declared := slices.IndexFunc(targets, func(t *BackendRef) bool { return t.Traffic.Released() })
	if declared < 0 {
		return nil, routingDecision{}, false
	}
	// HoldCap enters its backend as the head of the old ordering only, so with one in the set that ordering stays.
	if slices.ContainsFunc(targets, func(t *BackendRef) bool { return t.Admission == AdmissionHoldCap }) {
		return nil, routingDecision{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := targets[declared].Namespace + "/" + model
	view := stepView{epoch: targets[declared].Traffic.Epoch(), weights: weightsOf(targets)}
	if fresh != nil {
		if now, ok := fresh(); ok {
			view = now
		} else if set := r.sets[key]; set != nil {
			// The weighted backend is gone or declares nothing now, so this view is of the past and moves nothing on.
			view = stepView{epoch: set.current, weights: set.weights}
		}
	}
	set := r.creditEpoch(key, view.epoch, view.weights)
	epoch := set.current
	// What serves is read from the weights as they are now.
	// A backend whose weight went to zero since the candidates were read would otherwise stay in the list as a fallback.
	serving := make([]*BackendRef, 0, len(targets))
	for _, t := range targets {
		if !t.Traffic.Declared() || (t.Traffic.Weight() > 0 && set.weights[routeKey(t)] > 0) {
			serving = append(serving, t)
		}
	}
	// With nothing else to serve, sending nowhere would turn a rollback into an outage.
	if len(serving) == 0 {
		return nil, routingDecision{}, false
	}
	// Each weighted backend earns its percent of every request and is picked when a whole request has come together.
	// After n requests it has been picked for the whole part of n times its weight over 100, which is where the bound of one request comes from.
	var pick, rest *BackendRef
	left := 100
	for _, t := range serving {
		if !t.Traffic.Declared() {
			if rest == nil {
				rest = t
			}
			continue
		}
		earned := min(set.weights[routeKey(t)], left)
		left -= earned
		set.credit[routeKey(t)] += earned
		if set.credit[routeKey(t)] >= 100 && (pick == nil || set.credit[routeKey(t)] > set.credit[routeKey(pick)]) {
			pick = t
		}
	}
	switch {
	case pick != nil:
		set.credit[routeKey(pick)] -= 100
	case rest != nil:
		pick = rest
	default:
		// Every backend that serves is weighted and none has a whole request yet, so the first takes it.
		pick = serving[0]
	}
	ordered := make([]*BackendRef, 0, len(serving))
	ordered = append(ordered, pick)
	for _, t := range serving {
		if t != pick {
			ordered = append(ordered, t)
		}
	}
	// A weight that cannot be read names no epoch, and a count of no epoch is nobody's evidence.
	// A reader refuses a scrape that holds one, which would keep every other release of this gateway from being judged.
	var tally *stepTally
	if epoch != "" {
		tally = &stepTally{r: r,
			key: stepKey{set: key, namespace: pick.Namespace, name: pick.Name, uid: pick.UID, epoch: epoch}}
		r.countsOf(tally.key).started++
	}
	routingDecisions.WithLabelValues(routingWeighted, pick.Namespace, pick.Name, routeWeighted).Inc()
	return ordered, routingDecision{policy: routingWeighted, backend: pick, reason: routeWeighted, step: tally,
		done: tally.close, move: func(*BackendRef) {}, firstContent: func() {}}, true
}

// judge counts how the pick ended, once.
func (t *stepTally) judge(how func(*stepCounts)) {
	if t == nil {
		return
	}
	t.r.mu.Lock()
	defer t.r.mu.Unlock()
	if t.judged {
		return
	}
	t.judged = true
	// The counts may have been forgotten with their epoch, and a reply this late is then nobody's evidence.
	if c := t.r.steps[t.key]; c != nil {
		how(c)
	}
}

// endedHere reports whether the client or the gateway's own lease ended the request, whatever the attempt then reported.
func endedHere(caller context.Context, leaseLost *atomic.Bool) bool {
	return caller.Err() != nil || (leaseLost != nil && leaseLost.Load())
}

// failed is a failed attempt.
//
// The picked backend is always attempted first, so the first failure is its own, also when a fallback then rescues the request.
// A later one is the fallback's, and finds the pick judged already.
// An attempt the client or the gateway's own lease ended is reported as a failure too, and is no finding about the backend.
func (t *stepTally) failed(caller context.Context, leaseLost *atomic.Bool) {
	if endedHere(caller, leaseLost) {
		return
	}
	t.judge(func(c *stepCounts) { c.failed++ })
}

// finish is the end of a request that was handed to a backend.
//
// refused says the gateway did not open it, which is no finding about the backend.
// A reply the client left or the gateway's own lease cut is none either.
// A 5xx counts although no failure was reported for it, because an engine's own 503 is passed on as an answer.
// After a failure was counted this changes nothing, so a fallback's answer is never taken for the pick's.
func (t *stepTally) finish(caller context.Context, leaseLost *atomic.Bool, code int, answered bool, cut string, refused bool) {
	switch {
	// With no cause named, a client that is gone or a lease that was lost is the cause.
	// The gateway answers 502 itself for an attempt it cancelled before the headers, and that is not the engine's answer.
	case refused, cut == cutShortClient, cut == cutShortLease, cut == "" && endedHere(caller, leaseLost):
		t.judge(func(c *stepCounts) { c.unjudged++ })
	case cut != "":
		t.judge(func(c *stepCounts) { c.failed++ })
	case !answered:
		t.judge(func(c *stepCounts) { c.unjudged++ })
	case code >= http.StatusInternalServerError:
		t.judge(func(c *stepCounts) { c.failed++ })
	default:
		t.judge(func(c *stepCounts) { c.ok++ })
	}
}

// close ends a pick that nothing judged, such as a request refused in admission.
func (t *stepTally) close() {
	if t == nil {
		return
	}
	t.once.Do(func() { t.judge(func(c *stepCounts) { c.unjudged++ }) })
}

// counts returns a copy of the counts of one backend in one epoch.
func (r *router) counts(b *BackendRef, model, epoch string) stepCounts {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.steps[stepKey{set: b.Namespace + "/" + model, namespace: b.Namespace, name: b.Name, uid: b.UID, epoch: epoch}]; c != nil {
		return *c
	}
	return stepCounts{}
}

var (
	releaseStepPicksDesc = prometheus.NewDesc(releasesteps.SeriesStepPicks,
		"Requests the weights picked a backend for, by the epoch that routed them and by how the pick ended; started counts every pick.",
		[]string{"namespace", "name", "uid", "epoch", "outcome"}, nil)
	releaseStepEpochDesc = prometheus.NewDesc(releasesteps.SeriesStepEpoch,
		"The epoch this process credits a weighted model's picks to, as a 1; it credits no other epoch of that model any more.",
		[]string{"namespace", "model", "epoch"}, nil)
)

const releaseStepListTimeout = 2 * time.Second

// releaseStepCollector reports the counts and, in the same reading, the epoch each model has moved on to.
type releaseStepCollector struct {
	reader client.Reader
	router *router
}

// Describe sends the two descriptors this collector emits.
func (c *releaseStepCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- releaseStepPicksDesc
	ch <- releaseStepEpochDesc
}

// Collect moves every weighted model on to the epoch the cache shows and then reports the counts, under the router's lock.
//
// The order is the point.
// A reader takes the epoch gauge as this process's word that it credits an older epoch no more.
// That is true from the moment the lock is taken here, and the counts in the same reading are the ones the word is about.
// A gateway that gets no request would otherwise never learn of a new epoch, and its closed cohort could never be judged.
//
// The list is read under the lock as well.
// The cache only moves forward, so what is listed here is no older than what any pick already counted saw, and a model is never forgotten on a view from before its release began.
// The reader is the informer cache, which answers from memory.
func (c *releaseStepCollector) Collect(ch chan<- prometheus.Metric) {
	r := c.router
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), releaseStepListTimeout)
	defer cancel()
	var list platformv1.InferenceDeploymentList
	listed := true
	if err := c.reader.List(ctx, &list); err != nil {
		// The counts are still reported, and no model is moved on, so nothing is said that is not known.
		log.Log.WithName("gateway").Error(err, "cannot list inferencedeployments for the release step counts")
		listed = false
	}
	slices.SortFunc(list.Items, func(a, b platformv1.InferenceDeployment) int {
		switch {
		case olderInfD(&a, &b):
			return -1
		case olderInfD(&b, &a):
			return 1
		}
		return 0
	})
	// The epoch of a model is that of its oldest backend a release gave a weight, as routeByWeight reads it.
	byModel := map[string][]*BackendRef{}
	for i := range list.Items {
		ref := backendRefOf(&list.Items[i])
		byModel[ref.Namespace+"/"+ref.Model] = append(byModel[ref.Namespace+"/"+ref.Model], ref)
	}
	seen := map[string]bool{}
	for key, refs := range byModel {
		if i := slices.IndexFunc(refs, func(t *BackendRef) bool { return t.Traffic.Released() }); i >= 0 {
			seen[key] = true
			r.creditEpoch(key, refs[i].Traffic.Epoch(), weightsOf(refs))
		}
	}
	for key, set := range r.sets {
		// A model whose weight is gone has no release, and its counts would otherwise stay for the life of the process.
		if listed && !seen[key] {
			r.forget(key)
			delete(r.sets, key)
			continue
		}
		namespace, model, _ := strings.Cut(key, "/")
		ch <- prometheus.MustNewConstMetric(releaseStepEpochDesc, prometheus.GaugeValue, 1, namespace, model, set.current)
	}
	for k, n := range r.steps {
		for outcome, v := range map[string]uint64{releasesteps.OutcomeStarted: n.started, releasesteps.OutcomeOK: n.ok,
			releasesteps.OutcomeFailed: n.failed, releasesteps.OutcomeUnjudged: n.unjudged} {
			ch <- prometheus.MustNewConstMetric(releaseStepPicksDesc, prometheus.CounterValue, float64(v),
				k.namespace, k.name, string(k.uid), k.epoch, outcome)
		}
	}
}

// weightsNow looks again at the backends that declared a weight when the request read them.
// It reports false when none of them is there with a weight a release gave any more.
func (s *Server) weightsNow(ctx context.Context, targets []*BackendRef) (stepView, bool) {
	var now []*BackendRef
	for _, t := range targets {
		if !t.Traffic.Declared() {
			continue
		}
		// A later object of the same name is another deployment, whose weight was not given to this one.
		if ref, err := s.backendNow(ctx, t); err == nil && ref.UID == t.UID && ref.Traffic.Declared() {
			now = append(now, ref)
		}
	}
	released := slices.IndexFunc(now, func(t *BackendRef) bool { return t.Traffic.Released() })
	if released < 0 {
		return stepView{}, false
	}
	return stepView{epoch: now[released].Traffic.Epoch(), weights: weightsOf(now)}, true
}

// RegisterReleaseStepMetric adds the release step counts to the registry /metrics serves.
// It is a method for the reason RegisterBackendAdmissionMetric is one: the collector needs the client.
func (s *Server) RegisterReleaseStepMetric() error {
	return metrics.Registry.Register(&releaseStepCollector{reader: s.Client, router: s.routerFor()})
}
