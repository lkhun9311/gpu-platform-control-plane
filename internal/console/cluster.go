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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	resourcehelper "k8s.io/component-helpers/resource"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

// The bounds of the cluster reads; all are settings and not measurements.
const (
	// clusterPage is how many objects one call to the apiserver returns, so that a page of whole Pods stays under maxSourceAnswer.
	clusterPage = 50
	// maxClusterObjects is how many objects of one kind are read for one answer.
	maxClusterObjects = 2000
	// maxListed is how many rows one answer holds.
	maxListed = 500
)

const (
	platformAPI = "/apis/platform.lkhun9311.github.io/v1"
	kueueAPI    = "/apis/kueue.x-k8s.io/v1beta1"

	gpuResource = corev1.ResourceName("nvidia.com/gpu")
	// quotaGPUs is how a ResourceQuota names the GPUs it counts.
	quotaGPUs = corev1.ResourceName("requests.nvidia.com/gpu")
)

// clusterKind is one list the console reads, and what an answer calls it.
type clusterKind struct {
	source, path string
	// fields is a field selector of this server's own.
	fields string
}

// Every path is written out here, and no part of one comes from a browser.
var (
	nodeKind         = clusterKind{source: "nodes", path: "/api/v1/nodes"}
	nodeHealthKind   = clusterKind{source: "nodeHealth", path: platformAPI + "/nodehealths"}
	policyKind       = clusterKind{source: "quotaPolicies", path: platformAPI + "/gpuquotapolicies"}
	trainingKind     = clusterKind{source: "trainingJobs", path: platformAPI + "/mltrainingjobs"}
	recoveryKind     = clusterKind{source: "recoveryTests", path: platformAPI + "/workloadruns"}
	clusterQueueKind = clusterKind{source: "clusterQueues", path: kueueAPI + "/clusterqueues"}
	localQueueKind   = clusterKind{source: "localQueues", path: kueueAPI + "/localqueues"}
	workloadKind     = clusterKind{source: "workloads", path: kueueAPI + "/workloads"}
	namespaceQuota   = clusterKind{source: "resourceQuotas", path: "/api/v1/resourcequotas"}
	// A Pod without a node holds nothing yet, and one that ended holds nothing any more.
	placedPods = clusterKind{source: "pods", path: "/api/v1/pods", fields: "spec.nodeName!=,status.phase!=Succeeded,status.phase!=Failed"}
)

var errNotAList = errors.New("its answer holds no list")

// objectName is the apiserver's own rule for an object's name, so nothing else can reach its path.
var objectName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// clusterRoutes are the administrators' reads of the cluster.
// They are listed in one place, so a test asks each of them as everyone who may not read it.
func (s *Server) clusterRoutes() map[string]http.HandlerFunc {
	routes := map[string]http.HandlerFunc{}
	for path, read := range map[string]func(context.Context, *http.Request) (any, *fault){
		"/api/v1/ops/nodes":                          s.gpuNodes,
		"/api/v1/ops/queues":                         s.queues,
		"/api/v1/ops/waiting-workloads":              s.waitingWorkloads,
		"/api/v1/ops/training-jobs":                  s.trainingJobs,
		"/api/v1/ops/quotas":                         s.quotas,
		"/api/v1/ops/recovery-tests":                 s.recoveryTests,
		"/api/v1/ops/deployments/{namespace}/{name}": s.deploymentDetail,
	} {
		routes[path] = s.opsRead(s.opsReads, func(ctx context.Context, _ session, r *http.Request) (any, *fault) {
			if refused := noParams(r); refused != nil {
				return nil, refused
			}
			return read(ctx, r)
		})
	}
	return routes
}

// noParams refuses a query on a read that has none.
// Dropped without a word, a selector somebody typed would read as if it had been applied.
func noParams(r *http.Request) *fault {
	if r.URL.RawQuery != "" {
		return badRequest("this read takes no parameters")
	}
	return nil
}

// clusterRead gathers the sources of one answer, which are asked side by side.
type clusterRead struct {
	s       *Server
	ctx     context.Context
	wait    sync.WaitGroup
	mu      sync.Mutex
	sources map[string]opsSource
	cut     bool
}

func (s *Server) clusterRead(ctx context.Context) *clusterRead {
	return &clusterRead{s: s, ctx: ctx, sources: map[string]opsSource{}}
}

func (c *clusterRead) note(name string, src opsSource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sources[name] = src
}

// known reports whether a source answered, and answered in full.
func (c *clusterRead) known(k clusterKind) bool {
	return c.sources[k.source].State == incident.Answered
}

// rows are a list that is shown row by row, so a part of it is still worth showing.
func rows[T any](c *clusterRead, k clusterKind, into *[]T) {
	c.wait.Go(func() {
		items, cut, err := listCluster[T](c.ctx, c.s, k)
		if err != nil {
			c.note(k.source, missing(k.source, err))
			return
		}
		*into = items
		c.note(k.source, answered(""))
		if cut {
			c.mu.Lock()
			c.cut = true
			c.mu.Unlock()
		}
	})
}

// figures are a list that only sums and joins are made of.
// Cut, it would give a number that is too low and looks right, so it counts as missing.
func figures[T any](c *clusterRead, k clusterKind, into *[]T) {
	c.wait.Go(func() {
		items, cut, err := listCluster[T](c.ctx, c.s, k)
		switch {
		case err != nil:
			c.note(k.source, missing(k.source, err))
		case cut:
			c.note(k.source, opsSource{incident.Missing, k.source + ": it has more than " + strconv.Itoa(maxClusterObjects) + " objects, so figures from it would be too low"})
		default:
			*into = items
			c.note(k.source, answered(""))
		}
	})
}

// listCluster reads one kind page by page, and says whether there was more than it reads.
func listCluster[T any](ctx context.Context, s *Server, k clusterKind) (items []T, cut bool, err error) {
	q := url.Values{"limit": {strconv.Itoa(clusterPage)}}
	if k.fields != "" {
		q.Set("fieldSelector", k.fields)
	}
	for {
		var page struct {
			Kind     string          `json:"kind"`
			Metadata metav1.ListMeta `json:"metadata"`
			Items    []T             `json:"items"`
		}
		if err := s.readWhole(ctx, incident.Endpoint{URL: s.cfg.KubernetesURL}, k.path, q, &page); err != nil {
			return nil, false, err
		}
		// Any other JSON decodes to no items, which would read as an empty cluster.
		if !strings.HasSuffix(page.Kind, "List") {
			return nil, false, errNotAList
		}
		items = append(items, page.Items...)
		if page.Metadata.Continue == "" {
			return items, false, nil
		}
		if len(items) >= maxClusterObjects {
			return items, true, nil
		}
		q.Set("continue", page.Metadata.Continue)
	}
}

// listed sorts rows and keeps as many as an answer holds.
func listed[T any](c *clusterRead, all []T, order func(a, b T) int) []T {
	slices.SortStableFunc(all, order)
	if len(all) > maxListed {
		c.cut = true
		all = all[:maxListed]
	}
	if all == nil {
		all = []T{}
	}
	return all
}

// newestFirst orders by a time that every stored object has, and then by name so that equal times keep their places.
func newestFirst(a, b metav1.Time, nameA, nameB string) int {
	return cmp.Or(b.Compare(a.Time), strings.Compare(nameA, nameB))
}

// tenants says whose namespace each one is, by the policies that target it.
type tenants map[string][]string

func tenantsOf(policies []platformv1.GPUQuotaPolicy) tenants {
	t := tenants{}
	for _, p := range policies {
		if ns := p.Spec.TargetNamespace; !slices.Contains(t[ns], p.Spec.Tenant) {
			t[ns] = append(t[ns], p.Spec.Tenant)
		}
	}
	return t
}

// of is nil when no policy targets the namespace, or when two tenants' do and either answer would be a guess.
func (t tenants) of(namespace string) *string {
	if names := t[namespace]; len(names) == 1 && names[0] != "" {
		return &names[0]
	}
	return nil
}

// gpusOf is what the scheduler sets aside for a Pod, by the helper it uses itself.
func gpusOf(spec corev1.PodSpec) int64 {
	reqs := resourcehelper.PodRequests(&corev1.Pod{Spec: spec}, resourcehelper.PodResourcesOptions{SkipPodLevelResources: true})
	q := reqs[gpuResource]
	return q.Value()
}

// quantity is nil when the list does not name the resource, which is not the same as none of it.
func quantity(list corev1.ResourceList, name corev1.ResourceName) *int64 {
	q, ok := list[name]
	if !ok {
		return nil
	}
	return new(q.Value())
}

// blank is nil for an empty text, because the API leaves out what is not set.
func blank(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

// condition is one condition of an object, in the words of the controller that wrote it.
type condition struct {
	Type               string      `json:"type"`
	Status             string      `json:"status"`
	Reason             string      `json:"reason"`
	Message            string      `json:"message"`
	ObservedGeneration int64       `json:"observedGeneration"`
	LastTransitionTime metav1.Time `json:"lastTransitionTime"`
}

// activeQueue is whether Kueue admits into a queue, and why not.
// Active is nil while Kueue has not said.
type activeQueue struct {
	Active  *bool  `json:"active"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

func activeOf(conditions []metav1.Condition) activeQueue {
	c := meta.FindStatusCondition(conditions, "Active")
	if c == nil {
		return activeQueue{}
	}
	active := c.Status == metav1.ConditionTrue
	if active {
		return activeQueue{Active: &active}
	}
	return activeQueue{Active: &active, Reason: c.Reason, Message: c.Message}
}

// flavorGPUs adds up the GPUs of a queue over its flavors, and is nil when it has none to count.
func flavorGPUs(usage []kueuev1beta1.FlavorUsage, pick func(kueuev1beta1.ResourceUsage) int64) *int64 {
	var sum *int64
	for _, f := range usage {
		for _, r := range f.Resources {
			if r.Name == gpuResource {
				if sum == nil {
					sum = new(int64)
				}
				*sum += pick(r)
			}
		}
	}
	return sum
}

func usedGPUs(r kueuev1beta1.ResourceUsage) int64     { return r.Total.Value() }
func borrowedGPUs(r kueuev1beta1.ResourceUsage) int64 { return r.Borrowed.Value() }

// ownedBy is the UID of the policy an object was made for, or "" for one that somebody made by hand.
// A name is not enough, because a policy that was deleted and made again under the same name is another owner.
func ownedBy(o metav1.ObjectMeta) types.UID {
	if ref := metav1.GetControllerOf(&o); ref != nil && ref.Kind == "GPUQuotaPolicy" && strings.HasPrefix(ref.APIVersion, platformv1.GroupVersion.Group+"/") {
		return ref.UID
	}
	return ""
}

// recordedJSON reads an annotation that holds JSON, and leaves v as it is when it holds anything else.
func recordedJSON(text string, v any) {
	_ = json.Unmarshal([]byte(text), v)
}
