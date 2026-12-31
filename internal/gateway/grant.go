package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// grant is what admission gave a request: to be served by the first deployment, which was charged for it, and by any other only where admission allows a fallback.
//
// Its BackendRefs are snapshots: the request goes to a deployment only while a fresh look gives the same one again.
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

// grantEndedError is a request the gateway does not open, because the deployment it would go to, or the first one, is no longer what it was admitted to.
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
	// errChangedSince is a deployment of which anything a request is admitted, routed or sent by is different.
	errChangedSince = errors.New("the deployment changed since the request was admitted")
)

// settle looks again at who chooses each candidate's engine, puts that into the grant, and returns the candidates a request may still be sent to.
//
// The mode can change while a request waits in admission or for a slot, and the request then follows it, because what it was charged for is the same either way.
// Nothing else is taken over from the fresh look: a deployment that changed in any other way is for mayOpen to refuse.
func (s *Server) settle(ctx context.Context, g *grant) []*BackendRef {
	may := make([]*BackendRef, 0, len(g.may))
	for _, t := range g.may {
		held := *t
		// A candidate that is gone keeps what it had, and is refused when it is opened.
		if t.Name != "" {
			if now, err := s.backendNow(ctx, t); err == nil {
				held.enginePicking = now.enginePicking
			}
		}
		may = append(may, &held)
	}
	g.first, g.may = may[0], may
	return delegatedTargets(may)
}

// mayOpen decides whether a request may be opened to one backend under its grant.
//
// Whatever sends a request, or the prompt in it, asks here before it connects and again right before it sends: the first attempt, a fallback, a replay on a new connection and the question to an endpoint picker.
// The grant is looked at each time and not only the backend, because it ends for a fallback too once the deployment that was charged has changed.
// TestEveryWayToAnEngineAsksTheGrant keeps this the only door.
func (s *Server) mayOpen(ctx context.Context, g *grant, to *BackendRef) error {
	i := slices.IndexFunc(g.may, func(t *BackendRef) bool { return routeKey(t) == routeKey(to) })
	if i < 0 {
		return errNotGranted
	}
	if err := s.unchanged(ctx, g.first); err != nil {
		return g.end(err)
	}
	if i == 0 {
		return nil
	}
	if err := s.unchanged(ctx, g.may[i]); err != nil {
		// Refused by the gateway and not by that deployment, so it is answered as such and counted as nobody's failure.
		// The grant itself stands, because what was charged has not changed.
		return &grantEndedError{err}
	}
	return nil
}

// unchanged reports whether a deployment is not what the snapshot of it says.
//
// The whole value is compared and no property is named, because each one that was named left the next to be found.
// So a change that would have done this request no harm ends it as well, and its client is told to send it again.
func (s *Server) unchanged(ctx context.Context, held *BackendRef) error {
	// About the model's other deployments, so no snapshot of this one can say it.
	if held.URL.Scheme != schemeTLS && s.wantsTLSNow(ctx, held) {
		return errTLSRequired
	}
	// Only a test fabricates a backend, by an address without a name or through refsOverride, and nothing in the cluster describes it.
	if held.Name == "" || s.refsOverride != nil {
		return nil
	}
	// The cache answers this read and has no transient failures, so an error means that the deployment is gone.
	now, err := s.backendNow(ctx, held)
	if err != nil {
		return fmt.Errorf("%w: %w", errGoneSince, err)
	}
	was, is := asGranted(oneOrMore(*held)), asGranted(oneOrMore(*now))
	if !reflect.DeepEqual(was, is) {
		return fmt.Errorf("%w: %s", errChangedSince, strings.Join(changedFields(&was, &is), ", "))
	}
	return nil
}

// oneOrMore keeps of the engine count only what the gateway asks of it, whether there is more than one.
//
// An autoscaler moves the count just when requests wait, and each step would otherwise end every waiting request.
func oneOrMore(b BackendRef) BackendRef {
	b.Engines = min(b.Engines, 2)
	return b
}

// changedFields names what differs, for the log alone.
func changedFields(a, b *BackendRef) (names []string) {
	va, vb := reflect.ValueOf(*a), reflect.ValueOf(*b)
	for _, f := range reflect.VisibleFields(va.Type()) {
		if f.IsExported() && !reflect.DeepEqual(va.FieldByIndex(f.Index).Interface(), vb.FieldByIndex(f.Index).Interface()) {
			names = append(names, f.Name)
		}
	}
	return names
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
		return t.s.mayOpen(req.Context(), t.pl.grant, t.pl.targets[0])
	}
	i := slices.IndexFunc(t.pl.targets, func(b *BackendRef) bool { return b.URL.Host == req.URL.Host && b.URL.Scheme == req.URL.Scheme })
	if i < 0 {
		return errNotGranted
	}
	return t.s.mayOpen(req.Context(), t.pl.grant, t.pl.targets[i])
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
