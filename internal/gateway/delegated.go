package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/tracing"
)

// Delegated traffic: the engine of each request is the one the deployment's llm-d endpoint picker names, or none.
// docs/superpowers/specs/2026-12-22-delegated-traffic-design.md says why the gateway asks the picker itself and what its evidence shows.

const (
	// HeaderEndpointSelection is who chose the engine Pod of a deployment that asks for Delegated: Delegated, or Service while no picker has been ready yet.
	// A deployment that does not ask for it gets none of these headers.
	HeaderEndpointSelection = "X-Endpoint-Selection"
	// HeaderEndpointPicked is the Pod the picker named.
	HeaderEndpointPicked = "X-Endpoint-Picked"
	// HeaderEndpointServed is the Pod that owns the far end of the connection the response came over.
	// It is absent when that address changed hands while the engine was answering, because then nobody can say.
	HeaderEndpointServed = "X-Endpoint-Served"
	// HeaderEndpointPickID names the question the picker answered, and the picker logs its choice under it.
	HeaderEndpointPickID = "X-Endpoint-Pick-Id"
)

// endpointHeaders are the gateway's own statements about who served, which an engine must not be able to make.
var endpointHeaders = []string{HeaderEndpointSelection, HeaderEndpointPicked, HeaderEndpointServed, HeaderEndpointPickID}

const (
	// pickBudget is how long one request keeps asking before it is refused.
	// It is long enough for a picker's replacement to take over and short enough that a client is told while it still waits.
	pickBudget = 2 * time.Second
	// pickRetryDelay is the pause between two questions, during which an EndpointSlice or a new picker can arrive.
	pickRetryDelay = 50 * time.Millisecond
	// pickPatience is how long one picker is waited for before another that is ready, or a mode turned off, ends the wait.
	pickPatience = pickBudget / 4
	// pickLookAge is how old a look at a deployment's pickers may be for the requests waiting there to share it.
	pickLookAge = pickRetryDelay / 2
	// placeRounds is how often a request is placed again because its engine went or the mode changed while it waited for an in-flight slot.
	placeRounds = 3
)

// The error codes of a request no engine served because of its picker.
const (
	codePickerUnavailable = "endpoint_picker_unavailable"
	codePickerRefused     = "endpoint_picker_refused"
	codePickerRejected    = "endpoint_picker_rejected_request"
	codePickInvalid       = "endpoint_pick_invalid"
)

// codeAdmittedChanged is a request whose deployment stopped being the one it was admitted to, for a reason no picker had a part in.
const codeAdmittedChanged = "admitted_backend_changed"

// The outcomes of endpointPicks.
const (
	pickOutcomePicked     = "picked"
	pickOutcomeNotInForce = "not_in_force"
)

// endpointPicks counts requests to deployments that ask for Delegated, by how the engine was chosen or why none was.
var endpointPicks = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "gpuaas_gateway_endpoint_picks_total",
	Help: "Requests to deployments with endpointSelection Delegated, by outcome: picked, not_in_force (served through the Service before the first picker was ready), or the error code the request was refused with.",
}, []string{"tenant", "model", "outcome"})

func init() { metrics.Registry.MustRegister(endpointPicks) }

// delegation is what an InferenceDeployment's spec and status say about who chooses its engine Pod.
type delegation int

const (
	// delegationNone is a deployment that does not ask for a picker.
	delegationNone delegation = iota
	// delegationPending asks for one that has not been ready yet, so the Service still serves.
	delegationPending
	// delegationInForce sends requests where the picker says, or nowhere.
	delegationInForce
)

// delegationOf reads the mode in force.
//
// The spec turns the mode off at once, and only the status turns it on, so nobody is refused while the first picker starts.
// The DelegatedRoutingReady condition is not consulted for that: a picker that fails must leave requests refused and not hand them to the Service.
func delegationOf(d *platformv1.InferenceDeployment) delegation {
	switch {
	case d.Spec.EndpointSelection != platformv1.EndpointSelectionDelegated:
		return delegationNone
	case d.Status.EndpointSelection != platformv1.EndpointSelectionDelegated:
		return delegationPending
	}
	return delegationInForce
}

// pickerConflicted reports that something else holds the picker's name, as serviceConflicted does for the engine's Service.
// The observed generation is not compared, for the reason given there.
func pickerConflicted(d *platformv1.InferenceDeployment) bool {
	c := meta.FindStatusCondition(d.Status.Conditions, platformv1.ConditionDelegatedRoutingReady)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == platformv1.ReasonDelegatedRoutingConflict
}

// delegatedTargets is the candidates a request may be sent to once a delegated deployment is among them, as holdCapTargets is for HoldCap.
//
// A delegated head is served only by its own picker's choice.
// A delegated deployment in the tail is dropped, because the attempt loop would enter it by its Service.
func delegatedTargets(targets []*BackendRef) []*BackendRef {
	if len(targets) > 0 && targets[0].Delegation == delegationInForce {
		return targets[:1]
	}
	kept := make([]*BackendRef, 0, len(targets))
	for _, t := range targets {
		if t.Delegation != delegationInForce {
			kept = append(kept, t)
		}
	}
	return kept
}

// refreshTargets reads the candidates again after admission, because a request can wait there while any of them changes.
//
// It only takes candidates away, and gives back none at all once the first is gone.
// Admission was granted for that one, so another in its place would get work that no cap, turn or bucket of its own has counted.
func (s *Server) refreshTargets(ctx context.Context, targets []*BackendRef) []*BackendRef {
	out := make([]*BackendRef, 0, len(targets))
	for i, t := range targets {
		mode, err := s.targetNow(ctx, t)
		if err != nil && i == 0 {
			return nil
		}
		if err != nil {
			continue
		}
		fresh := *t
		fresh.Delegation = mode
		out = append(out, &fresh)
	}
	return delegatedTargets(out)
}

var (
	// errTransportChanged is a candidate whose engines are not reached the way they were when the request was admitted.
	errTransportChanged = errors.New("the deployment changed how its engines are reached after the request was admitted")
	// errModelChanged is a candidate that no longer serves the model the request asks for.
	errModelChanged = errors.New("the deployment serves another model since the request was admitted")
	// errHoldCapSince is a candidate that holds requests now, and this one was admitted without a turn there.
	errHoldCapSince = errors.New("the deployment came under HoldCap after the request was admitted")
)

// targetNow is one candidate's mode as the cache has it at this moment, or why the admission of a request no longer covers the candidate.
// A candidate that is gone or cannot be read keeps what it had: the cache answers these reads, and it has no transient failures.
func (s *Server) targetNow(ctx context.Context, t *BackendRef) (delegation, error) {
	if t.URL.Scheme != schemeTLS && s.wantsTLSNow(ctx, t) {
		return t.Delegation, errTLSRequired
	}
	var d platformv1.InferenceDeployment
	if t.Name == "" || s.Client.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: t.Name}, &d) != nil {
		return t.Delegation, nil
	}
	// Routed by the model it served then; what it serves now, and whether that may go out in the clear, was never asked.
	if d.Spec.Model.Name != t.Model {
		return t.Delegation, errModelChanged
	}
	if engineScheme(&d) != t.URL.Scheme {
		return t.Delegation, errTransportChanged
	}
	if mode, _ := backendAdmission(&d); mode == AdmissionHoldCap && t.Admission != AdmissionHoldCap {
		return t.Delegation, errHoldCapSince
	}
	return delegationOf(&d), nil
}

// endpoint is one Pod of a Service, as the EndpointSlices give it.
type endpoint struct {
	addr  netip.AddrPort
	pod   string
	uid   types.UID
	ready bool
	// service is the UID of the Service whose slice this is, or empty for a slice no Service controls.
	service types.UID
}

// endpointsOf lists the Pods behind a Service.
func (s *Server) endpointsOf(ctx context.Context, namespace, service string) ([]endpoint, error) {
	var list discoveryv1.EndpointSliceList
	if err := s.Client.List(ctx, &list, client.InNamespace(namespace), client.MatchingLabels{discoveryv1.LabelServiceName: service}); err != nil {
		return nil, fmt.Errorf("list endpointslices of %s/%s: %w", namespace, service, err)
	}
	var out []endpoint
	for i := range list.Items {
		// Kubernetes makes the Service the controller of each slice it writes for it, by UID, so a slice of an earlier or later Service of the name is told apart.
		var service types.UID
		if ref := metav1.GetControllerOf(&list.Items[i]); ref != nil && ref.Kind == "Service" {
			service = ref.UID
		}
		for _, e := range list.Items[i].Endpoints {
			if e.TargetRef == nil || e.TargetRef.Kind != "Pod" {
				continue
			}
			for _, a := range e.Addresses {
				ip, err := netip.ParseAddr(a)
				if err != nil {
					continue
				}
				for _, p := range list.Items[i].Ports {
					if p.Port != nil {
						// A nil Ready means ready, as the API defines it.
						out = append(out, endpoint{addr: netip.AddrPortFrom(ip.Unmap(), uint16(*p.Port)), //nolint:gosec // the API bounds a port to 65535
							pod: e.TargetRef.Name, uid: e.TargetRef.UID, ready: e.Conditions.Ready == nil || *e.Conditions.Ready, service: service})
					}
				}
			}
		}
	}
	return out, nil
}

// behind keeps the endpoints of the Service with this UID, and none for an empty one.
func behind(eps []endpoint, service types.UID) []endpoint {
	return slices.DeleteFunc(eps, func(e endpoint) bool { return service == "" || e.service != service })
}

// endpointAt is the endpoint that owns addr, if any does.
func endpointAt(eps []endpoint, addr netip.AddrPort) (endpoint, bool) {
	for _, e := range eps {
		if e.addr == addr {
			return e, true
		}
	}
	return endpoint{}, false
}

// pickError is a request no engine will serve, with what its client is told.
type pickError struct {
	status int
	code   string
	msg    string
	// again says that asking once more may end differently.
	again bool
	// atOnce says that there is somewhere else to go already, so the pause before asking again would only use up the budget.
	atOnce bool
	cause  error
}

// errPickerLeft is why a wait ended that leavePicker ended.
var errPickerLeft = errors.New("another picker is ready, or none is asked any more")

func (e *pickError) Error() string {
	if e.cause != nil {
		return e.code + ": " + e.cause.Error()
	}
	return e.code + ": " + e.msg
}

func (e *pickError) Unwrap() error { return e.cause }

func unavailable(picker, why string, cause error) *pickError {
	return &pickError{status: http.StatusServiceUnavailable, code: codePickerUnavailable, again: true, cause: cause,
		msg: "the endpoint picker " + picker + " " + why + ", and no engine is chosen without it"}
}

func invalidPick(picker, why string) *pickError {
	return &pickError{status: http.StatusServiceUnavailable, code: codePickInvalid, again: true,
		msg: "the endpoint picker " + picker + " " + why}
}

// pickEndpoint asks the deployment's picker which engine serves this request, and asks again within pickBudget while the answer cannot be used.
//
// Asking again is not a fallback: every answer is still the picker's.
// A nil pick with a nil error means the deployment stopped being delegated meanwhile, and its Service serves.
func (s *Server) pickEndpoint(ctx context.Context, b *BackendRef, r *http.Request, body []byte) (_ *pick, err error) {
	// Opened here, so a request no picker is asked about has the trace it always had.
	ctx, span := s.tracer().Start(ctx, spanPick)
	defer func() {
		if err != nil {
			tracing.MarkFailed(span, "no engine was picked", err)
		}
		span.End()
	}()
	budget, cancel := context.WithTimeout(ctx, pickBudget)
	defer cancel()
	var last *pickError
	failed := map[netip.AddrPort]bool{}
	for {
		p, err := s.askPicker(ctx, budget, b, r, body, failed)
		if err == nil {
			return p, nil
		}
		pe, ok := errors.AsType[*pickError](err)
		if !ok {
			return nil, err
		}
		// A question the budget cut short says less than the answer before it.
		if last == nil || budget.Err() == nil {
			last = pe
		}
		if !pe.again {
			return nil, pe
		}
		if pe.atOnce {
			continue
		}
		select {
		case <-budget.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, last
		case <-time.After(pickRetryDelay):
		}
	}
}

// askPicker asks once.
// budget bounds the wait for the answer; the stream of an answered question outlives it.
// failed is the pickers this request got no usable pick from, which are asked again only when no other is ready.
func (s *Server) askPicker(ctx, budget context.Context, b *BackendRef, r *http.Request, body []byte, failed map[netip.AddrPort]bool) (*pick, error) {
	name := b.Name + platformv1.EndpointPickerSuffix
	var d platformv1.InferenceDeployment
	switch err := s.Client.Get(ctx, types.NamespacedName{Namespace: b.Namespace, Name: b.Name}, &d); {
	case apierrors.IsNotFound(err):
		return nil, &pickError{status: http.StatusServiceUnavailable, code: codePickerUnavailable, msg: "the deployment of the endpoint picker " + name + " was deleted"}
	case err != nil:
		return nil, unavailable(name, "could not be looked up", err)
	case delegationOf(&d) != delegationInForce:
		return nil, nil
	case pickerConflicted(&d):
		e := unavailable(name, "is held by something else", nil)
		e.again = false
		return nil, e
	}
	pickers, err := s.endpointsOf(ctx, b.Namespace, name)
	if err != nil {
		return nil, unavailable(name, "could not be looked up", err)
	}
	// The address and not the Service's name: a Service made again keeps its old address in DNS caches for a while.
	// Only behind the Service the operator recorded as its own: the name alone would lead prompts to whatever is made in its place.
	// A picker Service the operator has just made again is refused until its UID is recorded, which the budget usually covers.
	at := choosePicker(behind(pickers, d.Status.EndpointPickerServiceUID), failed)
	if !at.IsValid() {
		return nil, unavailable(name, "has no ready Pod", nil)
	}
	wait, leave := context.WithCancelCause(budget)
	defer leave(nil)
	// Nothing runs for a picker that answers in time, which is nearly every question.
	// It gets its own copy of failed, because it may still be looking when this question's outcome is written there.
	seen := maps.Clone(failed)
	impatient := time.AfterFunc(pickPatience, func() { s.leavePicker(wait, leave, b, at, seen) })
	defer impatient.Stop()
	p, err := s.pickers.ask(ctx, wait, at, name+"."+b.Namespace+".svc", name, r, body)
	if err != nil {
		failed[at] = true
		if pe, ok := errors.AsType[*pickError](err); ok {
			pe.atOnce = errors.Is(context.Cause(wait), errPickerLeft)
		}
		return nil, err
	}
	addr, err := netip.ParseAddrPort(p.answer)
	if err != nil {
		failed[at] = true
		p.abandon()
		return nil, invalidPick(name, "did not name exactly one address")
	}
	p.addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
	if err := s.confirmPick(ctx, b, p); err != nil {
		failed[at] = true
		p.abandon()
		return nil, err
	}
	return p, nil
}

// leavePicker ends the wait for the picker at one address once there is somewhere better to go: another ready picker that has not failed this request, or a mode turned off.
// While there is neither, a slow picker keeps the whole budget, because it is the only one that can answer.
func (s *Server) leavePicker(wait context.Context, leave context.CancelCauseFunc, b *BackendRef, at netip.AddrPort, failed map[netip.AddrPort]bool) {
	for {
		var d platformv1.InferenceDeployment
		if s.Client.Get(wait, types.NamespacedName{Namespace: b.Namespace, Name: b.Name}, &d) == nil {
			// The mode first, because the look at the pickers can take a while and a mode turned off needs none.
			elsewhere := delegationOf(&d) != delegationInForce
			if !elsewhere {
				pickers, err := s.pickerLook.at(wait, s, b.Namespace, b.Name+platformv1.EndpointPickerSuffix)
				elsewhere = err == nil && slices.ContainsFunc(behind(pickers, d.Status.EndpointPickerServiceUID), func(e endpoint) bool {
					return e.ready && e.addr != at && !failed[e.addr]
				})
			}
			if elsewhere {
				leave(errPickerLeft)
				return
			}
		}
		select {
		case <-wait.Done():
			return
		case <-time.After(pickRetryDelay):
		}
	}
}

// pickerLooks is the last look at each deployment's pickers, for the requests waiting there to share.
//
// Listing walks every cached EndpointSlice of the namespace, and a busy picker that stalls has many requests waiting for it at once.
type pickerLooks struct {
	mu   sync.Mutex
	last map[types.NamespacedName]*pickerLook
}

type pickerLook struct {
	// used is when a request last asked for this look, under pickerLooks.mu.
	used time.Time

	// mu is one deployment's, so a slow look keeps no other deployment's requests waiting.
	mu      sync.Mutex
	taken   time.Time
	pickers []endpoint
}

// of is the shared look at one picker Service, made if there is none.
func (l *pickerLooks) of(key types.NamespacedName) *pickerLook {
	l.mu.Lock()
	defer l.mu.Unlock()
	// The unused ones go for every deployment and not only this one, so a deleted one is not kept for good.
	maps.DeleteFunc(l.last, func(_ types.NamespacedName, k *pickerLook) bool { return time.Since(k.used) > pickBudget })
	if l.last == nil {
		l.last = map[types.NamespacedName]*pickerLook{}
	}
	k, ok := l.last[key]
	if !ok {
		k = &pickerLook{}
		l.last[key] = k
	}
	k.used = time.Now()
	return k
}

// at is the endpoints of a picker Service, at most pickLookAge old.
// Requests that come at once wait for one look.
func (l *pickerLooks) at(ctx context.Context, s *Server, namespace, service string) ([]endpoint, error) {
	k := l.of(types.NamespacedName{Namespace: namespace, Name: service})
	k.mu.Lock()
	defer k.mu.Unlock()
	if began := time.Now(); began.Sub(k.taken) > pickLookAge {
		pickers, err := s.endpointsOf(ctx, namespace, service)
		if err != nil {
			return nil, err
		}
		k.taken, k.pickers = began, pickers
	}
	// A copy, because behind filters in place.
	return slices.Clone(k.pickers), nil
}

// choosePicker is the ready picker to ask, or none.
//
// Two are ready while one replaces the other.
// Every request prefers the same one, so that all of them meet the same prefix index, and turns to the other when that one gives no usable answer: a Pod that is gone stays listed for a while, and one that is going may know engines that are gone.
func choosePicker(pickers []endpoint, failed map[netip.AddrPort]bool) netip.AddrPort {
	var ready []netip.AddrPort
	for _, e := range pickers {
		if e.ready {
			ready = append(ready, e.addr)
		}
	}
	if len(ready) == 0 {
		return netip.AddrPort{}
	}
	slices.SortFunc(ready, netip.AddrPort.Compare)
	fresh := slices.DeleteFunc(slices.Clone(ready), func(a netip.AddrPort) bool { return failed[a] })
	if len(fresh) == 0 {
		// Each has failed once, so they start over: the reason may have passed.
		clear(failed)
		fresh = ready
	}
	return fresh[0]
}

// confirmPick checks that the picked address is a ready endpoint of this deployment, and records whose it is.
//
// Only a slice of the serving Service the operator recorded counts, for a Service made in its place could select another deployment's Pods.
// Pod addresses are reused, so without this a late or wrong answer could take one tenant's prompt to another's engine.
func (s *Server) confirmPick(ctx context.Context, b *BackendRef, p *pick) error {
	name := b.Name + platformv1.EndpointPickerSuffix
	var d platformv1.InferenceDeployment
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: b.Namespace, Name: b.Name}, &d); err != nil {
		return unavailable(name, "answered, and its answer could not be checked", err)
	}
	engines, err := s.endpointsOf(ctx, b.Namespace, b.Name)
	if err != nil {
		return unavailable(name, "answered, and its answer could not be checked", err)
	}
	e, ok := endpointAt(behind(engines, d.Status.EngineServiceUID), p.addr)
	if !ok || !e.ready || (p.uid != "" && e.uid != p.uid) {
		return invalidPick(name, "named an address that is not a ready engine of this deployment")
	}
	p.pod, p.uid = e.pod, e.uid
	return nil
}

// refusePick answers a request its picker placed nowhere.
func (s *Server) refusePick(ctx context.Context, w http.ResponseWriter, tenant, model, rid string, err error) {
	pe, ok := errors.AsType[*pickError](err)
	if !ok {
		// The client left while the picker was being asked; nothing reads this answer.
		pe = &pickError{status: http.StatusServiceUnavailable, code: codePickerUnavailable, msg: "the request ended before an engine was chosen"}
	}
	log.FromContext(ctx).Error(err, "no engine was chosen; refusing", "tenant", tenant, "model", model, "request_id", rid, "code", pe.code)
	// No picker had a part in this one.
	if pe.code != codeAdmittedChanged {
		endpointPicks.WithLabelValues(tenant, model, pe.code).Inc()
	}
	requests.WithLabelValues(tenant, model, strconv.Itoa(pe.status)).Inc()
	if pe.status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	writeJSONErrorCode(w, pe.status, pe.code, pe.msg)
}

// placement is where a request goes once every refusal before the proxy is behind it: to a pick, or to the targets' Services when pick is nil.
type placement struct {
	targets []*BackendRef
	pick    *pick
	// pending is a deployment that asks for a picker and is still served through its Service.
	pending bool
}

// place decides who chooses the engine of an admitted request, and has the picker choose when it is the picker.
func (s *Server) place(ctx context.Context, r *http.Request, targets []*BackendRef) (placement, error) {
	targets = s.refreshTargets(ctx, targets)
	if len(targets) == 0 {
		// Refused and not admitted again: a second wait could end in the same place, and the client's own retry is judged from the start.
		return placement{}, &pickError{status: http.StatusServiceUnavailable, code: codeAdmittedChanged,
			msg: "the deployment this request was admitted to changed while the request waited, and it is sent to no other; send it again"}
	}
	head := targets[0]
	if head.Delegation == delegationInForce {
		body, err := bodyOf(r)
		if err != nil {
			return placement{}, err
		}
		p, err := s.pickEndpoint(ctx, head, r, body)
		if err != nil {
			return placement{}, err
		}
		if p != nil {
			return placement{targets: targets, pick: p}, nil
		}
		// Turned off while the picker was being asked, so the response carries no claim about a picker at all.
		return placement{targets: targets}, nil
	}
	return placement{targets: targets, pending: head.Delegation == delegationPending}, nil
}

// placeAndReserve settles where an admitted request goes and takes its in-flight slot, or answers it and returns false.
//
// The picker is asked before the slot is taken, because a slot stands for a request being served and this one may yet be refused.
// So a slow picker costs a tenant none of its cap, whose reservation stays the last refusal.
// The placement and the lease are always safe to give back.
func (s *Server) placeAndReserve(rs *requestSpan, w http.ResponseWriter, r *http.Request, targets []*BackendRef, tenant, model, rid string) (placement, InflightLease, bool) {
	for range placeRounds {
		pl, err := s.place(rs.ctx, r, targets)
		if err != nil {
			s.refusePick(rs.ctx, w, tenant, model, rid, err)
			return placement{}, noLease{}, false
		}
		lease, ok := s.acquireInflight(rs.ctx, w, tenant, model, rid)
		if !ok {
			return pl, noLease{}, false
		}
		if s.stands(rs.ctx, &pl) {
			pl.announce(w, tenant, model)
			return pl, lease, true
		}
		// The slot goes back before the picker is asked again, for the reason it was not taken before the first time.
		lease.Release()
		pl.abandon()
	}
	s.refusePick(rs.ctx, w, tenant, model, rid, &pickError{status: http.StatusServiceUnavailable, code: codePickInvalid,
		msg: "the engines of this deployment kept changing while the request was being placed"})
	return placement{}, noLease{}, false
}

// stands reports whether the placement still holds after the wait for an in-flight slot: the mode is the one it was made under, and a picked engine is still there.
func (s *Server) stands(ctx context.Context, pl *placement) bool {
	now := s.refreshTargets(ctx, pl.targets)
	switch inForce := len(now) > 0 && now[0].Delegation == delegationInForce; {
	case pl.pick != nil:
		return inForce && s.confirmPick(ctx, now[0], pl.pick) == nil
	case inForce || len(now) == 0:
		return false
	}
	// A fallback that became delegated meanwhile is no longer one.
	pl.targets, pl.pending = now, now[0].Delegation == delegationPending
	return true
}

// announce says on the response who chose, before the engine is asked, so a response that fails afterwards still says it.
func (pl placement) announce(w http.ResponseWriter, tenant, model string) {
	if pl.pending {
		endpointPicks.WithLabelValues(tenant, model, pickOutcomeNotInForce).Inc()
		w.Header().Set(HeaderEndpointSelection, platformv1.EndpointSelectionService)
	}
	if pl.pick == nil {
		return
	}
	endpointPicks.WithLabelValues(tenant, model, pickOutcomePicked).Inc()
	w.Header().Set(HeaderEndpointSelection, platformv1.EndpointSelectionDelegated)
	w.Header().Set(HeaderEndpointPicked, pl.pick.pod)
	w.Header().Set(HeaderEndpointPickID, pl.pick.id)
}

// abandon drops an unfinished pick.
func (pl placement) abandon() {
	if pl.pick != nil {
		pl.pick.abandon()
	}
}

// urls are the addresses the attempt loop may dial: the picked Pod and nothing else, or each target's Service.
func (pl placement) urls() []*url.URL {
	if pl.pick != nil {
		// The CRD refuses a picker beside mutual TLS; one admitted before that rule fails its handshake here, because no certificate names an address.
		return []*url.URL{{Scheme: pl.targets[0].URL.Scheme, Host: pl.pick.addr.String()}}
	}
	out := make([]*url.URL, 0, len(pl.targets))
	for _, t := range pl.targets {
		out = append(out, t.URL)
	}
	return out
}

// transportFor is the shared transport, or for a pick one that proves where the request went.
func (s *Server) transportFor(ctx context.Context, w http.ResponseWriter, pl placement) http.RoundTripper {
	if pl.pick == nil {
		if len(pl.targets) < 2 {
			return s.sharedTransport()
		}
		return fallbackTransport{base: s.sharedTransport(), head: pl.targets[0].URL.Host, enter: func(to *url.URL) error {
			for _, t := range pl.targets[1:] {
				if t.URL.Host != to.Host {
					continue
				}
				mode, err := s.targetNow(ctx, t)
				if err != nil {
					return err
				}
				if mode == delegationInForce {
					return errFallbackDelegated
				}
			}
			return nil
		}}
	}
	return pickedTransport{base: s.engineTransport(), want: pl.pick.addr, onServed: func() {
		// Looked up again now that the engine has answered; a draining Pod is no longer ready and still the one that served.
		engines, err := s.endpointsOf(ctx, pl.targets[0].Namespace, pl.targets[0].Name)
		if err != nil {
			return
		}
		if e, ok := endpointAt(engines, pl.pick.addr); ok && e.uid == pl.pick.uid {
			w.Header().Set(HeaderEndpointServed, e.pod)
		}
	}}
}

// errFallbackDelegated is a fallback that became delegated after the attempts were listed, and is entered only by its picker's choice.
var errFallbackDelegated = errors.New("the fallback deployment is delegated to its endpoint picker now")

// fallbackTransport looks at a fallback's mode when it is entered, because dialling the head can take seconds.
type fallbackTransport struct {
	base  http.RoundTripper
	head  string
	enter func(to *url.URL) error
}

// RoundTrip implements http.RoundTripper.
func (t fallbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != t.head {
		if err := t.enter(req.URL); err != nil {
			return nil, err
		}
	}
	return t.base.RoundTrip(req)
}

// engineTransport is the transport for picked addresses.
// It has no proxy setting, because a proxy would be one more party deciding where the request goes.
func (s *Server) engineTransport() http.RoundTripper {
	s.pickedOnce.Do(func() {
		t := newTransport(s.responseHeaderTimeout)
		t.Proxy = nil
		s.picked = t
	})
	return s.picked
}

// errServedElsewhere is a response that came over a connection to another address than the one picked.
var errServedElsewhere = errors.New("the response came from another address than the picked one")

// pickedTransport sends a request to the picked address and refuses an answer from any other.
type pickedTransport struct {
	base     http.RoundTripper
	want     netip.AddrPort
	onServed func()
}

// RoundTrip implements http.RoundTripper.
func (t pickedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var from netip.AddrPort
	ctx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
		// Called again when a dead pooled connection is replaced, so the last one is the one that carried the request.
		from = netip.AddrPort{}
		if a, err := netip.ParseAddrPort(i.Conn.RemoteAddr().String()); err == nil {
			from = netip.AddrPortFrom(a.Addr().Unmap(), a.Port())
		}
	}})
	out := req.Clone(ctx)
	// The name the inference extension gives this header, so an engine's log can be joined to the choice; the caller's own was removed before this.
	out.Header.Set(HeaderDestinationEndpoint, t.want.String())
	resp, err := t.base.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	if from != t.want {
		_ = resp.Body.Close()
		return nil, errServedElsewhere
	}
	t.onServed()
	return resp, nil
}

// bodyOf reads the request's buffered body without consuming it.
func bodyOf(r *http.Request) ([]byte, error) {
	rc, err := r.GetBody()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}
