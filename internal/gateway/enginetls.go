package gateway

import (
	"errors"
	"net/http"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
)

const (
	schemePlain = "http"
	schemeTLS   = "https"
)

// errFallbackPlain is a fallback without TLS behind a head that has it.
// Entering it would let whoever can make the head unreachable have the prompt sent in the clear.
var errFallbackPlain = errors.New("the fallback deployment is reached over plain HTTP and the first one over mutual TLS")

// errFallbackMoved is a fallback whose transport changed after the attempts were listed, so its address says http for an engine that is to get nothing in the clear, or the other way round.
var errFallbackMoved = errors.New("the fallback deployment changed its transport while the first one was being tried")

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

// gatewayCertificateFailed reports a failure of the gateway's own certificate, which no engine can mend and which is answered 503 rather than 502.
func gatewayCertificateFailed(code string) bool {
	return code == enginetls.CodeNotConfigured || code == enginetls.CodeCertificateMissing || code == enginetls.CodeCertificateExpired
}
