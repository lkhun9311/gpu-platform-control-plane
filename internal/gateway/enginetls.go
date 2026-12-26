package gateway

import (
	"context"
	"net/http"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
)

const (
	schemePlain = "http"
	schemeTLS   = "https"
)

// errTLSRequired refuses a request that only plain deployments are left to serve, although one of the model's asks for TLS.
var errTLSRequired = enginetls.Required()

const tlsRequiredMessage = "a deployment of this model asks for mutual TLS, and none that has it can take the request"

// wantsTLS decides for a tenant's whole model whether its requests may go out in the clear.
//
// One deployment that is reached over TLS is enough, whether or not it can serve just now.
// Whoever can take that one away would otherwise have its prompts sent in the clear to the next.
func wantsTLS(serving []platformv1.InferenceDeployment) bool {
	return slices.ContainsFunc(serving, func(d platformv1.InferenceDeployment) bool { return engineScheme(&d) == schemeTLS })
}

// wantsTLSNow is wantsTLS for the deployments that serve t's model at this moment.
// A list that cannot be read counts as one that asks for it.
func (s *Server) wantsTLSNow(ctx context.Context, t *BackendRef) bool {
	// Only a test's fabricated backend has no name, and nothing in the cluster describes it.
	if t.Name == "" {
		return false
	}
	var list platformv1.InferenceDeploymentList
	err := s.Client.List(ctx, &list, client.InNamespace(t.Namespace), client.MatchingFields{ModelNameIndex: t.Model})
	return err != nil || wantsTLS(list.Items)
}

// encryptedTargets keeps the targets a request may still be sent to: all of them, or those over TLS once the model asks for it.
func (s *Server) encryptedTargets(ctx context.Context, targets []*BackendRef) []*BackendRef {
	if len(targets) == 0 || !s.wantsTLSNow(ctx, targets[0]) {
		return targets
	}
	return slices.DeleteFunc(targets, func(t *BackendRef) bool { return t.URL.Scheme != schemeTLS })
}

// engineScheme is how d's engines are reached.
//
// The spec turns TLS on at once, so nothing goes out in the clear after somebody asked for it, and requests are refused until an engine answers with a certificate.
// The status keeps it on after the spec turned it off, until the controller reports that no engine expects TLS any more.
// The controller writes it before it renders the first engine that does, so a change that is taken back halfway is covered too.
func engineScheme(d *platformv1.InferenceDeployment) string {
	if d.Spec.EngineTransport == platformv1.EngineTransportMTLS || d.Status.EngineTransport == platformv1.EngineTransportMTLS {
		return schemeTLS
	}
	return schemePlain
}

// engineRoundTripper sends each request the way its URL says, and an https one only with the gateway's certificate.
type engineRoundTripper struct {
	plain     http.RoundTripper
	encrypted *enginetls.Transport
}

// RoundTrip implements http.RoundTripper.
func (t engineRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	switch {
	case req.URL.Scheme != schemeTLS:
		return t.plain.RoundTrip(req)
	case t.encrypted == nil:
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, enginetls.NotConfigured()
	}
	return t.encrypted.RoundTrip(req)
}

// OpenEngineTLS is the transport for engines that require mutual TLS, with the certificate in dir, or nil for an empty dir.
func OpenEngineTLS(dir string) (*enginetls.Transport, error) {
	if dir == "" {
		return nil, nil
	}
	l, err := enginetls.Open(dir)
	if err != nil {
		return nil, err
	}
	return enginetls.NewTransport(l, newTransport(0)), nil
}

// UseEngineTLS installs what OpenEngineTLS returned.
func (s *Server) UseEngineTLS(t *enginetls.Transport) { s.engineTLS = t }

// refusedByGateway reports a refusal that is the gateway's own, which no engine was asked about and which is answered 503 rather than 502.
func refusedByGateway(code string) bool {
	return code == enginetls.CodeRequired || code == enginetls.CodeNotConfigured || code == enginetls.CodeCertificateMissing || code == enginetls.CodeCertificateExpired
}
