package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/types"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// grant is what admission gave a request: to be served by the first deployment, which was charged for it, and by any other only where admission allows a fallback.
type grant struct {
	first *BackendRef
	// may is the first and the fallbacks, in order.
	may []*BackendRef
	// ended is set once the grant was found not to stand, so its charge can go back.
	ended atomic.Bool
}

// newGrant is the grant of a request just admitted; pinned says that only the first was charged, so no other may serve.
func newGrant(targets []*BackendRef, pinned bool) *grant {
	return &grant{first: targets[0], may: forwardTargets(pinned, targets)}
}

const (
	// codeGrantEnded is a request whose deployment stopped being the one it was admitted to.
	codeGrantEnded = "admitted_backend_changed"
	// Refused and not admitted again: a second wait could end in the same place, and the client's own retry is judged from the start.
	grantEndedMessage = "the deployment this request was admitted to changed before the request was sent, and it is sent to no other; send it again"
)

// grantEndedError is a request that is opened nowhere, because the deployment it was admitted to is no longer what it was.
type grantEndedError struct{ why error }

func (e *grantEndedError) Error() string { return codeGrantEnded + ": " + e.why.Error() }
func (e *grantEndedError) Unwrap() error { return e.why }

// end records that the grant does not stand, and why.
func (g *grant) end(why error) error {
	g.ended.Store(true)
	return &grantEndedError{why}
}

// giveBack returns what admission spent on the first deployment when the grant ended before anything was sent.
// A reservation is not returned here: it goes back by itself however the request ends.
func (g *grant) giveBack(admitter Admitter, meta RequestMeta, reason string, spentAt time.Time) {
	if g.ended.Load() {
		refundAdmission(admitter, meta, g.first, reason, spentAt)
	}
}

func grantEnded(err error) bool {
	_, ok := errors.AsType[*grantEndedError](err)
	return ok
}

var (
	// errNotGranted is an address no candidate of the grant has.
	errNotGranted = errors.New("the request was not admitted to this backend")
	// errGoneSince is a deployment that was deleted.
	errGoneSince = errors.New("the deployment is gone since the request was admitted")
	// errReplacedSince is a deployment that was deleted and made again under its name.
	errReplacedSince = errors.New("the deployment was replaced by another of its name since the request was admitted")
	// errServiceSince is a deployment whose Service is somebody else's by now.
	errServiceSince = errors.New("the deployment's Service was taken over after the request was admitted")
	// errModelChanged is a deployment that no longer serves the model the request asks for.
	errModelChanged = errors.New("the deployment serves another model since the request was admitted")
	// errTransportChanged is a deployment whose engines are not reached the way they were.
	errTransportChanged = errors.New("the deployment changed how its engines are reached after the request was admitted")
	// errHoldCapSince is a deployment that holds requests now, and this one was admitted without a turn there.
	errHoldCapSince = errors.New("the deployment came under HoldCap after the request was admitted")
	// errDelegatedNow is a deployment entered by its Service whose endpoint picker chooses the engine by now.
	errDelegatedNow = errors.New("the deployment is delegated to its endpoint picker now")
)

// mayOpen decides whether a request may be opened to one backend under its grant, and returns who chooses that backend's engine now.
//
// Whatever sends a request, or the prompt in it, asks here before it connects and again right before it sends: the first attempt, a fallback, a replay on a new connection and the question to an endpoint picker.
// The grant is looked at each time and not only the backend, because it ends for a fallback too once the deployment that was charged has changed.
// TestEveryWayToAnEngineAsksTheGrant keeps this the only door.
func (s *Server) mayOpen(ctx context.Context, g *grant, to *BackendRef) (delegation, error) {
	if !slices.ContainsFunc(g.may, func(t *BackendRef) bool { return routeKey(t) == routeKey(to) }) {
		return to.Delegation, errNotGranted
	}
	mode, err := s.unchanged(ctx, g.first)
	if err != nil {
		return mode, g.end(err)
	}
	if routeKey(to) == routeKey(g.first) {
		return mode, nil
	}
	return s.unchanged(ctx, to)
}

// unchanged reports why a deployment is not what admission saw, and who chooses its engine now.
// It looks at everything the routing of a new request would, so no request is sent where one arriving now would not be routed.
func (s *Server) unchanged(ctx context.Context, t *BackendRef) (delegation, error) {
	if t.URL.Scheme != schemeTLS && s.wantsTLSNow(ctx, t) {
		return t.Delegation, errTLSRequired
	}
	var d platformv1.InferenceDeployment
	// Only a test fabricates a backend, by an address without a name or through refsOverride, and nothing in the cluster describes it.
	if t.Name == "" || s.refsOverride != nil {
		return t.Delegation, nil
	}
	// The cache answers this read and has no transient failures, so an error means that the deployment is gone.
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: t.Name}, &d); err != nil {
		return t.Delegation, fmt.Errorf("%w: %w", errGoneSince, err)
	}
	if d.UID != t.UID {
		return t.Delegation, errReplacedSince
	}
	if serviceConflicted(&d) {
		return t.Delegation, errServiceSince
	}
	// Routed by the model it served then; what it serves now, and whether that may go out in the clear, was never asked.
	if d.Spec.Model.Name != t.Model {
		return t.Delegation, errModelChanged
	}
	if engineScheme(&d) != t.URL.Scheme || servingPort(&d) != t.Port {
		return t.Delegation, errTransportChanged
	}
	if mode, _ := backendAdmission(&d); mode == AdmissionHoldCap && t.Admission != AdmissionHoldCap {
		return t.Delegation, errHoldCapSince
	}
	return delegationOf(&d), nil
}

// grantedTransport opens every request of a placement under its grant.
type grantedTransport struct {
	s    *Server
	pl   placement
	base http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
//
// It asks twice, before the connection is looked for and before the prompt is read into it, because reaching a backend can take seconds and the grant can end in them.
func (t *grantedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ask := func() error { return t.ask(req) }
	if err := ask(); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	if req.Body == nil || req.Body == http.NoBody {
		return t.base.RoundTrip(req)
	}
	out := req.Clone(req.Context())
	out.Body = &askingBody{ReadCloser: req.Body, ask: ask}
	if again := req.GetBody; again != nil {
		out.GetBody = func() (io.ReadCloser, error) {
			b, err := again()
			if err != nil {
				return nil, err
			}
			return &askingBody{ReadCloser: b, ask: ask}, nil
		}
	}
	return t.base.RoundTrip(out)
}

func (t *grantedTransport) ask(req *http.Request) error {
	if t.pl.pick != nil {
		_, err := t.s.mayOpen(req.Context(), t.pl.grant, t.pl.targets[0])
		return err
	}
	i := slices.IndexFunc(t.pl.targets, func(b *BackendRef) bool { return b.URL.Host == req.URL.Host && b.URL.Scheme == req.URL.Scheme })
	if i < 0 {
		return errNotGranted
	}
	mode, err := t.s.mayOpen(req.Context(), t.pl.grant, t.pl.targets[i])
	if err != nil || mode != delegationInForce {
		return err
	}
	// Admitted to be entered by its Service, which the first one no longer may be; a fallback is only one that cannot take over.
	if routeKey(t.pl.targets[i]) == routeKey(t.pl.grant.first) {
		return t.pl.grant.end(errDelegatedNow)
	}
	return errDelegatedNow
}

// askingBody asks once more when the first byte of the prompt is wanted, which is when the connection is there.
type askingBody struct {
	io.ReadCloser
	ask   func() error
	asked bool
}

func (b *askingBody) Read(p []byte) (int, error) {
	if !b.asked {
		if err := b.ask(); err != nil {
			return 0, err
		}
		b.asked = true
	}
	return b.ReadCloser.Read(p)
}
