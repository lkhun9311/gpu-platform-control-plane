package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// pickerNoEndpoints is the reason llm-d gives, in pickerReasonHeader, when it knows no engine to send a request to.
	pickerNoEndpoints  = "rejected-no-endpoints"
	pickerReasonHeader = "x-llm-d-request-dropped-reason"

	// pickerConnIdle is how long an unused connection to a picker is kept, so pickers that were replaced do not pile up.
	pickerConnIdle = time.Minute
	// pickerGoodbye bounds how long an ended request waits, off the request's path, for the picker to acknowledge the end.
	pickerGoodbye = time.Second
)

// endpointPickers is the gateway's ext-proc client side: one connection per picker Pod, shared by every request.
// The zero value is ready to use.
type endpointPickers struct {
	// roots verifies the pickers' certificates; nil accepts any, because a v1.1.0 picker without a mounted certificate signs its own and no name in it can be checked.
	roots *x509.CertPool

	mu    sync.Mutex
	conns map[pickerConnKey]*pickerConn
}

// pickerConnKey holds the name as well as the address, because the name is what a certificate is checked against.
type pickerConnKey struct {
	addr netip.AddrPort
	name string
}

type pickerConn struct {
	cc *grpc.ClientConn
	// streams is the questions open on it, and idleSince when the last one ended.
	streams   int
	idleSince time.Time
}

// pick is one answered question.
type pick struct {
	// id names the question to the picker, which logs its choice under it.
	id string
	// answer is the picker's own words, and addr what they mean once checked.
	answer string
	addr   netip.AddrPort
	pod    string
	uid    types.UID

	stream extprocv3.ExternalProcessor_ProcessClient
	cancel context.CancelFunc
	// drained is closed when the picker has nothing more to say.
	drained chan struct{}
	once    sync.Once
}

// tlsFor is the client side of a picker's TLS.
func (c *endpointPickers) tlsFor(name string) *tls.Config {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"}, ServerName: name, RootCAs: c.roots}
	// NetworkPolicy and the write access tenants lack stand in for a certificate here, and confirmPick bounds what an answer can do.
	cfg.InsecureSkipVerify = c.roots == nil //nolint:gosec // see roots
	return cfg
}

// acquire returns the connection to a picker, dialling it on first use, and drops those no question has used for a while.
func (c *endpointPickers) acquire(key pickerConnKey) (*pickerConn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, pc := range c.conns {
		if k != key && pc.streams == 0 && time.Since(pc.idleSince) > pickerConnIdle {
			_ = pc.cc.Close()
			delete(c.conns, k)
		}
	}
	pc := c.conns[key]
	if pc == nil {
		// The default backoff grows to two minutes, for which a picker that came back would still be refused.
		cc, err := grpc.NewClient("passthrough:///"+key.addr.String(),
			// A Pod's address is inside the cluster, and a proxy from the environment would read the prompt or fail to reach it.
			grpc.WithNoProxy(),
			grpc.WithTransportCredentials(credentials.NewTLS(c.tlsFor(key.name))),
			grpc.WithConnectParams(grpc.ConnectParams{MinConnectTimeout: pickBudget,
				Backoff: backoff.Config{BaseDelay: pickRetryDelay, Multiplier: 1.6, Jitter: 0.2, MaxDelay: time.Second}}),
			// A picker that vanished without closing its connection is noticed by this; its server allows a ping every 10 s.
			grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 15 * time.Second, Timeout: 3 * time.Second}))
		if err != nil {
			return nil, err
		}
		pc = &pickerConn{cc: cc}
		if c.conns == nil {
			c.conns = map[pickerConnKey]*pickerConn{}
		}
		c.conns[key] = pc
	}
	pc.streams++
	return pc, nil
}

func (c *endpointPickers) release(pc *pickerConn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pc.streams--
	pc.idleSince = time.Now()
}

// headerValue is a header the picker may read.
func headerValue(k, v string) *corev3.HeaderValue {
	return &corev3.HeaderValue{Key: k, RawValue: []byte(v)}
}

// ask puts one request to the picker at addr and returns its answer unchecked.
//
// The picker is sent the method, path, content type and body, and an ID made here.
// It is sent no caller header, because llm-d reads several that pin or narrow the choice.
// It answers only after the whole body, so all of it is sent before the first receive.
// stillGranted is asked right before the body goes out, because reaching the picker can take as long as the budget and what allowed the question can end in it.
// The stream lives until the request ends, so the picker's count of running requests stays right; budget only bounds the wait.
func (c *endpointPickers) ask(ctx, budget context.Context, addr netip.AddrPort, serverName, picker string, r *http.Request, body []byte, stillGranted func() error) (*pick, error) {
	pc, err := c.acquire(pickerConnKey{addr, serverName})
	if err != nil {
		return nil, unavailable(picker, "could not be reached", err)
	}
	// Cut from the request's own cancellation, which fires as the handler returns and would take the goodbye with it; the handler ends every pick itself.
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &pick{id: newRequestID(), cancel: cancel, drained: make(chan struct{})}
	stopWaiting := context.AfterFunc(budget, cancel)
	fail := func(e *pickError) (*pick, error) {
		stopWaiting()
		cancel()
		c.release(pc)
		return nil, e
	}
	p.stream, err = extprocv3.NewExternalProcessorClient(pc.cc).Process(sctx,
		// Nothing is kept to be sent again, so gRPC does not repeat the prompt on another connection by itself and unasked.
		grpc.MaxRetryRPCBufferSize(0))
	if err != nil {
		return fail(unavailable(picker, "could not be reached", err))
	}
	headers := &corev3.HeaderMap{Headers: []*corev3.HeaderValue{headerValue(":method", r.Method), headerValue(":path", r.URL.Path),
		headerValue("content-type", "application/json"), headerValue("x-request-id", p.id)}}
	// A failed send is reported by the receive below, with the reason.
	_ = p.stream.Send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestHeaders{RequestHeaders: &extprocv3.HttpHeaders{Headers: headers}}})
	if err := sendPrompt(p.stream, body, stillGranted); err != nil {
		return fail(&pickError{status: http.StatusServiceUnavailable, code: codeGrantEnded, msg: grantEndedMessage, cause: err})
	}
	resp, err := p.stream.Recv()
	if err != nil {
		return fail(unavailable(picker, "did not answer", err))
	}
	if im := resp.GetImmediateResponse(); im != nil {
		return fail(withoutPick(picker, im))
	}
	if !stopWaiting() {
		// The budget ended as the answer arrived and has already cancelled the stream.
		return fail(unavailable(picker, "did not answer in time", budget.Err()))
	}
	var named []string
	for _, h := range resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders() {
		if strings.EqualFold(h.GetHeader().GetKey(), HeaderDestinationEndpoint) {
			v := string(h.GetHeader().GetRawValue())
			if v == "" {
				v = h.GetHeader().GetValue()
			}
			named = append(named, v)
		}
	}
	// Two names stay two, so the check for exactly one address refuses them.
	p.answer = strings.Join(named, ",")
	// The picker also sends the body back and acknowledges the end; read and dropped, or it would block on a full window.
	go func() {
		defer close(p.drained)
		defer c.release(pc)
		for {
			if _, err := p.stream.Recv(); err != nil {
				return
			}
		}
	}()
	return p, nil
}

// sendPrompt is the one place a prompt goes to a picker, and it goes only while stillGranted allows it.
func sendPrompt(stream extprocv3.ExternalProcessor_ProcessClient, body []byte, stillGranted func() error) error {
	if err := stillGranted(); err != nil {
		return err
	}
	_ = stream.Send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestBody{RequestBody: &extprocv3.HttpBody{Body: body, EndOfStream: true}}})
	return nil
}

// withoutPick reads an answer that names no engine; what the picker wrote for the client is logged and not passed on.
func withoutPick(picker string, im *extprocv3.ImmediateResponse) *pickError {
	cause := &pickerAnswer{status: int(im.GetStatus().GetCode()), detail: string(im.GetBody())}
	for _, h := range im.GetHeaders().GetSetHeaders() {
		if strings.EqualFold(h.GetHeader().GetKey(), pickerReasonHeader) {
			cause.reason = string(h.GetHeader().GetRawValue()) + h.GetHeader().GetValue()
		}
	}
	switch {
	case cause.reason == pickerNoEndpoints:
		return unavailable(picker, "knows no ready engine", cause)
	case cause.status >= 400 && cause.status < 500 && cause.status != http.StatusTooManyRequests:
		return &pickError{status: http.StatusBadRequest, code: codePickerRejected, cause: cause,
			msg: "the endpoint picker " + picker + " could not read this request as a chat completion"}
	}
	return &pickError{status: http.StatusServiceUnavailable, code: codePickerRefused, cause: cause,
		msg: "the endpoint picker " + picker + " refused to place this request"}
}

// pickerAnswer is what a picker said instead of a pick, for the log.
type pickerAnswer struct {
	status         int
	reason, detail string
}

func (a *pickerAnswer) Error() string {
	return "the picker answered " + strconv.Itoa(a.status) + " " + a.reason + ": " + a.detail
}

// abandon drops a question whose answer is not used.
func (p *pick) abandon() { p.once.Do(p.cancel) }

// finish tells the picker how the request ended, so it counts a served request as completed and a cut one as cancelled.
//
// It never waits on the request's path, and its failure changes nothing for the client: the picker was done deciding.
func (p *pick) finish(status int, whole bool) {
	if p == nil {
		return
	}
	p.once.Do(func() {
		if !whole {
			p.cancel()
			return
		}
		go func() {
			defer p.cancel()
			_ = p.stream.Send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseHeaders{ResponseHeaders: &extprocv3.HttpHeaders{
				Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{headerValue(":status", strconv.Itoa(status))}}}}})
			_ = p.stream.Send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseBody{ResponseBody: &extprocv3.HttpBody{EndOfStream: true}}})
			_ = p.stream.CloseSend()
			select {
			case <-p.drained:
			case <-time.After(pickerGoodbye):
			}
		}()
	})
}
