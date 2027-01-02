package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
)

// What each engine behind a deployment says it serves, asked for with the tenant's own key.
// docs/superpowers/specs/2026-12-26-served-revision-check-design.md says why the gateway asks every replica by address
// instead of sampling the Service, and who compares the answers with a release.

// ServedRevisionPath is where a tenant reads what each replica of one of its deployments serves.
const ServedRevisionPath = "GET /v1/gpuaas/deployments/{name}/served-revision"

const (
	// servedReplicaLimit is how many replicas one check asks.
	// A deployment with more gets an answer marked incomplete, which no caller may read as every replica.
	servedReplicaLimit = 64
	// servedParallel is how many replicas one check asks at once.
	servedParallel = 16
	// servedChecks is how many checks run at once over all tenants, each of which may have one.
	// One small request here becomes one to every replica, so the gateway bounds the sum as well.
	servedChecks = 16
	// servedReplicaTimeout bounds one replica, so an engine that hangs does not take the others' time.
	servedReplicaTimeout = 2 * time.Second
	// servedBudget bounds the whole check below the control API's own 10 s call limit.
	servedBudget = 8 * time.Second
	// servedFieldLimit is how long an address or a revision may be, because each is passed on for every replica.
	servedFieldLimit = 512
	// servedBodyLimit is far above a model list and far below what an engine could use to fill the gateway's memory.
	servedBodyLimit = 64 << 10
)

// The reasons a replica gave no answer to compare.
// They are fixed words, so an engine's address or a transport error never reaches the tenant.
const (
	servedNoAnswer   = "no_answer"
	servedBadStatus  = "model_list_status_"
	servedUnreadable = "model_list_unreadable"
	servedNotListed  = "model_not_listed"
	servedConflict   = "model_listed_with_conflict"
	servedAdapter    = "model_is_an_adapter"
	servedPodLeft    = "left_while_asked"
)

// ServedReplica is what one replica said.
type ServedReplica struct {
	Pod    string `json:"pod"`
	PodUID string `json:"podUID"`
	// Draining is true for a Pod being deleted, which still answers and is not one the deployment counts on.
	Draining bool `json:"draining"`
	// Answered is true when the engine listed the deployment's model name.
	Answered bool `json:"answered"`
	// Reason says why Answered is false.
	Reason string `json:"reason,omitempty"`
	// Model is the served name, Artifact the address the engine says it loaded, and Revision its revision.
	// vLLM reports the first two and no revision, so an empty field is unknown and not a match.
	Model    string `json:"model,omitempty"`
	Artifact string `json:"artifact,omitempty"`
	Revision string `json:"revision,omitempty"`
}

// ServedRevision is the gateway's answer: the deployment as its cache holds it, and every replica that can still answer.
type ServedRevision struct {
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`
	Model      string `json:"model"`
	// Uncovered is every way a request can reach something Replicas does not speak for, and is empty when there is none.
	Uncovered []string `json:"uncovered"`
	// Refusal is why the gateway refuses chat requests to the deployment now, or empty when it sends them on.
	// It is always sent, so a gateway that cannot say it is not read as one that refuses nothing.
	Refusal  string          `json:"refusal"`
	Replicas []ServedReplica `json:"replicas"`
}

// servedRevisionHandler asks every replica of a deployment that can answer what it serves.
//
// It walks the steps a chat request walks up to the choice of an engine: key, tenant, policy, rate limit, routing.
// A deployment the tenant's requests cannot reach is therefore not found here either.
func (s *Server) servedRevisionHandler(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), servedBudget)
	defer cancel()
	rid := r.Header.Get("X-Request-Id")
	if rid == "" {
		rid = newRequestID()
	}
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("request_id", StoredRequestID(rid)))
	tenant, ok, err := s.resolveTenant(ctx, r)
	if err != nil {
		log.FromContext(ctx).Error(err, "cannot read the api-keys secret")
		writeJSONErrorCode(w, http.StatusServiceUnavailable, "key_store_unavailable", "the api-keys secret could not be read")
		return
	}
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="gateway"`)
		writeJSONErrorCode(w, http.StatusUnauthorized, "unauthorized", "a valid API key is required")
		return
	}
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("tenant", tenant))
	policy, err := s.policyForTenant(ctx, tenant)
	if errors.Is(err, ErrNoPolicy) {
		writeJSONError(w, http.StatusForbidden, http.StatusText(http.StatusForbidden))
		return
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "policy lookup failed")
		writeJSONError(w, http.StatusBadGateway, http.StatusText(http.StatusBadGateway))
		return
	}
	if !s.servedCheckAllowed(ctx, w, tenant, policy) {
		return
	}
	done, busy := s.served.begin(tenant)
	if busy != 0 {
		w.Header().Set("Retry-After", "1")
		writeJSONErrorCode(w, busy, "served_revision_busy", "another served revision check is running")
		return
	}
	defer done()
	answer, err := s.servedRevisionOf(ctx, policy, r.PathValue("name"))
	if errors.Is(err, ErrNoRoute) {
		writeJSONErrorCode(w, http.StatusNotFound, "not_found", "no deployment of that name serves this tenant")
		return
	}
	if errors.Is(err, errTLSRequired) {
		// What a chat request for the model is answered, because no replica may be asked in the clear either.
		writeJSONErrorCode(w, http.StatusServiceUnavailable, enginetls.CodeRequired, tlsRequiredMessage)
		return
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "served revision lookup failed")
		writeJSONError(w, http.StatusBadGateway, http.StatusText(http.StatusBadGateway))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(answer)
}

// servedRuns holds the tenants whose check is running.
type servedRuns struct {
	mu      sync.Mutex
	tenants map[string]struct{}
}

// begin takes the tenant's one check, or returns the status to refuse with.
// A tenant's own engines decide how long its check lasts, so without a limit of its own it could hold every other
// tenant's checks up.
func (r *servedRuns) begin(tenant string) (done func(), refused int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, running := r.tenants[tenant]; running {
		return nil, http.StatusTooManyRequests
	}
	if len(r.tenants) >= servedChecks {
		return nil, http.StatusServiceUnavailable
	}
	if r.tenants == nil {
		r.tenants = map[string]struct{}{}
	}
	r.tenants[tenant] = struct{}{}
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.tenants, tenant)
	}, 0
}

// servedCheckAllowed takes one request from the tenant's rate limit, or answers the refusal and returns false.
// A check costs every engine a request, so a tenant pays for it from the budget its other requests come from.
func (s *Server) servedCheckAllowed(ctx context.Context, w http.ResponseWriter, tenant string, policy *platformv1.GPUQuotaPolicy) bool {
	limiter := s.rateLimiter()
	if limiter == nil {
		writeJSONError(w, http.StatusServiceUnavailable, http.StatusText(http.StatusServiceUnavailable))
		return false
	}
	ok, wait, err := limiter.Decide(ctx, tenant, policy.Spec.RateLimit)
	if err != nil {
		log.FromContext(ctx).Error(err, "rate limit could not be decided; refusing")
		w.Header().Set("Retry-After", "1")
		writeJSONErrorCode(w, http.StatusServiceUnavailable, "rate_limit_unavailable", "the shared rate limit store is unavailable")
		return false
	}
	if !ok {
		rateLimited.WithLabelValues(tenant).Inc()
		if wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(wait)))
		}
		writeJSONError(w, http.StatusTooManyRequests, http.StatusText(http.StatusTooManyRequests))
		return false
	}
	rateAdmitted.WithLabelValues(tenant).Inc()
	return true
}

// servedRevisionOf asks the replicas of the named deployment, or returns ErrNoRoute when the tenant is not routed to it.
func (s *Server) servedRevisionOf(ctx context.Context, policy *platformv1.GPUQuotaPolicy, name string) (*ServedRevision, error) {
	// An empty namespace would name an object in no namespace, as backendsFor explains.
	if policy.Spec.TargetNamespace == "" {
		return nil, ErrNoRoute
	}
	var d platformv1.InferenceDeployment
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: policy.Spec.TargetNamespace, Name: name}, &d); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil, ErrNoRoute
		}
		return nil, err
	}
	b := backendRefOf(&d)
	// The same routing a request for this model gets decides whether the deployment is reached at all.
	refs, err := s.backendsFor(ctx, policy, b.Model)
	if err != nil {
		return nil, err
	}
	if !s.requestsReach(refs, b.Name) {
		return nil, ErrNoRoute
	}
	before, _, err := s.servingEndpoints(ctx, b)
	if err != nil {
		return nil, err
	}
	answer := &ServedRevision{Namespace: b.Namespace, Name: b.Name, UID: string(b.UID), Generation: d.Generation,
		Model: b.Model}
	engines := before[:min(len(before), servedReplicaLimit)]
	answer.Replicas = make([]ServedReplica, len(engines))
	slots := make(chan struct{}, servedParallel)
	var wg sync.WaitGroup
	for i, e := range engines {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			answer.Replicas[i] = s.askServed(ctx, b, e)
		})
	}
	wg.Wait()
	// An address can pass to another Pod while it is asked, and the answer would then be filed under the wrong replica.
	now, uncovered, err := s.servingEndpoints(ctx, b)
	if err != nil {
		return nil, err
	}
	// What was left out is judged on this look, because every answer kept below is held to it as well.
	answer.Uncovered = append([]string{}, uncovered...)
	for i, e := range engines {
		// Held to both looks, because an address that two Pods had when it was asked may have one of them left by now.
		_, was := soleHolder(before, e)
		still, is := soleHolder(now, e)
		if !was || !is {
			answer.Replicas[i] = ServedReplica{Pod: e.pod, PodUID: string(e.uid), Reason: servedPodLeft}
		} else {
			// A Pod deleted while it was asked no longer counts as one of the deployment's own.
			answer.Replicas[i].Draining = still.terminating
		}
	}
	if unasked := slices.DeleteFunc(now, func(e endpoint) bool { return hasEndpoint(engines, e) }); len(unasked) > 0 {
		answer.Uncovered = append(answer.Uncovered,
			fmt.Sprintf("%d endpoint(s) were not asked, being past the limit of %d or new since", len(unasked), servedReplicaLimit))
	}
	// Engines that answer here serve nobody while a request is refused before it reaches one.
	// Asked last, so a picker lost while the engines answered counts.
	last, err := s.backendNow(ctx, b)
	if client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	if err != nil {
		return nil, ErrNoRoute
	}
	// Held to the rule a grant is held to, because what changed can send a request where nobody was asked: another Service, picker, model or transport.
	if err := s.unchanged(ctx, b); err != nil {
		log.FromContext(ctx).Info("the deployment changed during a served revision check", "deployment", b.Name, "error", err.Error())
		answer.Uncovered = append(answer.Uncovered, "what its requests are sent by changed while the engines were asked")
	}
	if last.URL.Scheme != schemeTLS && s.wantsTLSNow(ctx, last) {
		answer.Refusal = enginetls.CodeRequired + ": " + tlsRequiredMessage
	} else if _, refused := s.pickerFor(ctx, last, nil); refused != nil {
		// Without the cause, which is for the log and can name an address.
		log.FromContext(ctx).Info("the deployment's picker refuses requests", "deployment", b.Name, "error", refused.Error())
		answer.Refusal = refused.code + ": " + refused.msg
	} else if sentNothing(refs, last) {
		// The replicas were asked all the same, because their answer is what a release reads before it gives the deployment a weight.
		// With the refusal beside it nobody takes that answer for a deployment that serves.
		answer.Refusal = codeWeightZero + ": " + weightZeroMessage
	}
	return answer, nil
}

// soleHolder is e as eps has it, when no other Pod has its address there.
// Two slices can give one address to two Pods for a moment, and then an answer from it is nobody's.
func soleHolder(eps []endpoint, e endpoint) (endpoint, bool) {
	at := slices.DeleteFunc(slices.Clone(eps), func(o endpoint) bool { return o.addr != e.addr })
	if len(at) != 1 || at[0].uid != e.uid {
		return endpoint{}, false
	}
	return at[0], true
}

// requestsReach reports whether a chat request for these candidates can be sent to the named one.
func (s *Server) requestsReach(refs []*BackendRef, name string) bool {
	// Every request for them is refused, so none of them serves.
	if s.singleGatewayFeature(refs) != "" {
		return false
	}
	// The weights of a release choose the head before the fallbacks are pruned, so the old ordering says nothing of who is reached.
	// A release that could no longer ask its candidate or its old revision would hold for good.
	if heads, serving := weightedHeads(refs); len(heads) > 0 {
		return slices.ContainsFunc(refs, func(b *BackendRef) bool {
			// One at zero is asked all the same, and the answer says that it is sent nothing.
			return b.Name == name && (!slices.Contains(serving, b) || reachedUnder(heads, serving, b))
		})
	}
	// A policy may put any candidate at the head, and the head is always reached.
	if routingPolicyFor(refs) == "" {
		refs = reachableTargets(refs)
	}
	return slices.ContainsFunc(refs, func(b *BackendRef) bool { return b.Name == name })
}

// reachedUnder reports whether some request sent by the weights can end at b, as its head or as a fallback of another head.
func reachedUnder(heads, serving []*BackendRef, b *BackendRef) bool {
	return slices.ContainsFunc(heads, func(head *BackendRef) bool {
		order := []*BackendRef{head}
		for _, t := range serving {
			if t != head {
				order = append(order, t)
			}
		}
		return slices.Contains(reachableTargets(order), b)
	})
}

// servingEndpoints lists the engines of b that can answer a request, each address of each Pod once, in a stable order.
// A Pod with two addresses is asked at both, because either can be what a request reaches.
// A Pod being deleted is one of them although it is not ready: it drains the requests it has, a pooled connection still
// reaches it, and the Service sends to it when nothing else is ready.
//
// uncovered says, for each way a request can go to something that is not in the list, what that is.
// Every endpoint is thus asked, named there, or one that no request goes to.
func (s *Server) servingEndpoints(ctx context.Context, b *BackendRef) (engines []endpoint, uncovered []string, err error) {
	if s.LiveSlices == nil {
		return nil, nil, errors.New("no reader of the apiserver's own EndpointSlices is configured")
	}
	// The label is all kube-proxy goes by, so a slice that somebody else wrote carries requests as well.
	// The cache holds the slices with the operator's labels only, and would leave that one out without a word.
	var list discoveryv1.EndpointSliceList
	if err := s.LiveSlices.List(ctx, &list, client.InNamespace(b.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: b.Name}); err != nil {
		return nil, nil, fmt.Errorf("list the endpointslices of %s/%s: %w", b.Namespace, b.Name, err)
	}
	if list.Continue != "" {
		uncovered = append(uncovered, "the list of its endpoints is not whole")
	}
	eps, unplaced := endpointsIn(list.Items)
	picked := b.Delegation == delegationInForce
	// Under a picker no request goes through the Service, and confirmPick refuses all but a ready Pod behind the recorded one.
	if picked {
		// confirmPick goes by the cache, which can still call a Pod ready that the apiserver no longer does.
		cached, err := s.endpointsOf(ctx, b.Namespace, b.Name)
		if err != nil {
			return nil, nil, err
		}
		eps, unplaced = behind(append(eps, cached...), b.EngineService), nil
	}
	if n := len(unplaced); n > 0 {
		uncovered = append(uncovered, fmt.Sprintf("%d endpoint(s) of its Service name no Pod that can be asked", n))
	}
	var idle []endpoint
	out := make([]endpoint, 0, len(eps))
	for _, e := range eps {
		if e.ready || e.terminating {
			out = append(out, e)
		} else if !picked {
			idle = append(idle, e)
		}
	}
	if slices.ContainsFunc(out, func(e endpoint) bool { return e.service != out[0].service }) {
		// Nobody can say which of them the name reaches.
		uncovered = append(uncovered, "its endpoints belong to more than one Service")
	}
	slices.SortFunc(out, func(a, b endpoint) int {
		return cmp.Or(cmp.Compare(a.pod, b.pod), cmp.Compare(a.uid, b.uid), a.addr.Compare(b.addr))
	})
	// A Pod in two slices is draining when either says so.
	engines = out[:0]
	for _, e := range out {
		if n := len(engines); n > 0 && engines[n-1].uid == e.uid && engines[n-1].addr == e.addr {
			engines[n-1].terminating = engines[n-1].terminating || e.terminating
			continue
		}
		engines = append(engines, e)
	}
	// The Service opens no connection to a Pod that is not ready, and one it opened before still reaches it.
	// The controller's Ready leaves none of its own Pods in that state, so this waits for nobody but a Pod it does not count.
	idle = slices.DeleteFunc(idle, func(e endpoint) bool { return hasEndpoint(engines, e) })
	if n := len(idle); n > 0 {
		uncovered = append(uncovered, fmt.Sprintf("%d endpoint(s) of its Service are not ready, and an open connection can still reach them", n))
	}
	return engines, uncovered, nil
}

// hasEndpoint reports whether eps has e's Pod at e's address.
func hasEndpoint(eps []endpoint, e endpoint) bool {
	return slices.ContainsFunc(eps, func(o endpoint) bool { return o.uid == e.uid && o.addr == e.addr })
}

// servedModel is the part of an OpenAI model list's entry that says what is served.
// vLLM and the stub fill id and root; revision is this platform's addition, which only an engine built for it sends.
type servedModel struct {
	ID, Root, Revision, Parent string
}

// probe asks the engine at one address for its model list, and answers only what came from that address.
//
// It is the one way to an engine that asks no grant, because a grant is what admission gave a request and a probe is none.
// So it takes no request from its caller and has no body: nothing a client sent, neither prompt nor key, can go out by it.
// The rule on the clear holds for it all the same, since an answer that came without TLS could be anybody's.
func (s *Server) probe(ctx context.Context, b *BackendRef, at netip.AddrPort) (*http.Response, error) {
	// Looked at here and not once for the check, because a replica can wait seconds for its turn.
	// The whole deployment and not its transport alone: under a new model name, another deployment decides whether the clear is allowed.
	if err := s.unchanged(ctx, b); err != nil {
		return nil, err
	}
	host, base := at.String(), s.engineTransport()
	if b.URL.Scheme == schemeTLS {
		if s.engineTLS == nil {
			return nil, enginetls.NotConfigured()
		}
		base = s.engineTLS.PinnedTo(at)
		// The name a request expects of the engine, whose certificate names the Service and no address.
		// A picked request is sent to the address itself and fails its handshake there, so its probe has to fail as well.
		if b.Delegation != delegationInForce {
			host = b.URL.Host
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.URL.Scheme+"://"+host+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	return pickedTransport{base: base, want: at, onServed: func() {}}.RoundTrip(req)
}

// askServed asks one replica of b what it serves.
func (s *Server) askServed(ctx context.Context, b *BackendRef, e endpoint) ServedReplica {
	model := b.Model
	out := ServedReplica{Pod: e.pod, PodUID: string(e.uid)}
	ctx, cancel := context.WithTimeout(ctx, servedReplicaTimeout)
	defer cancel()
	resp, err := s.probe(ctx, b, e.addr)
	if err != nil {
		log.FromContext(ctx).Info("a replica gave no model list", "pod", e.pod, "error", err.Error())
		// The code a chat request is refused with, which is a fixed word as well, or no answer at all.
		out.Reason = cmp.Or(enginetls.ErrorCode(err), servedNoAnswer)
		return out
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		out.Reason = servedBadStatus + strconv.Itoa(resp.StatusCode)
		return out
	}
	list, err := readServedModels(resp.Body)
	if err != nil {
		out.Reason = servedUnreadable
		return out
	}
	for _, m := range list {
		if m.ID != model {
			continue
		}
		if len(m.Root) > servedFieldLimit || len(m.Revision) > servedFieldLimit {
			return ServedReplica{Pod: e.pod, PodUID: string(e.uid), Reason: servedUnreadable}
		}
		// An adapter answers under the name as well, and what it is built on is not what the release names.
		if m.Parent != "" {
			return ServedReplica{Pod: e.pod, PodUID: string(e.uid), Reason: servedAdapter}
		}
		// Every entry of the name is held to the others, because nobody can say which of two a request gets.
		if out.Answered && (out.Artifact != m.Root || out.Revision != m.Revision) {
			return ServedReplica{Pod: e.pod, PodUID: string(e.uid), Reason: servedConflict}
		}
		out.Answered, out.Model, out.Artifact, out.Revision = true, m.ID, m.Root, m.Revision
	}
	if out.Answered {
		return out
	}
	out.Reason = servedNotListed
	return out
}

// readServedModels reads one model list and nothing after it.
//
// It reads objects into maps and never into a struct, because encoding/json fills a struct's field from any key that
// folds to its name, so a look-alike would replace what the engine said under the name itself.
// A field this does not know, a look-alike included, is left out: vLLM's versions differ in the ones that say nothing of
// the model.
func readServedModels(body io.Reader) ([]servedModel, error) {
	raw, err := io.ReadAll(io.LimitReader(body, servedBodyLimit+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > servedBodyLimit {
		return nil, errors.New("the model list is too long")
	}
	var list map[string]json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	if err := noRepeatedKey(json.NewDecoder(bytes.NewReader(raw))); err != nil {
		return nil, err
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(list["data"], &entries); err != nil {
		return nil, err
	}
	models := make([]servedModel, len(entries))
	for i, e := range entries {
		m := &models[i]
		for name, to := range map[string]*string{"id": &m.ID, "root": &m.Root, "revision": &m.Revision, "parent": &m.Parent} {
			if v, given := e[name]; given {
				// A null, as vLLM gives for a parent it has not, leaves the field empty.
				if err := json.Unmarshal(v, to); err != nil {
					return nil, err
				}
			}
		}
	}
	return models, nil
}

// noRepeatedKey walks one JSON value and refuses an object that gives a key twice, of which a map keeps only the last.
func noRepeatedKey(d *json.Decoder) error {
	t, err := d.Token()
	if err != nil {
		return err
	}
	open, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if open == '{' {
			k, err := d.Token()
			if err != nil {
				return err
			}
			key := k.(string)
			if seen[key] {
				return errors.New("a key is given twice")
			}
			seen[key] = true
		}
		if err := noRepeatedKey(d); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}
