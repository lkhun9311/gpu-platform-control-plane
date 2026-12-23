// Command forcedpicker is an endpoint picker that sends every request to the one address written on its InferencePool.
//
// hack/delegated-traffic-kind.sh runs it in the place of llm-d's picker, under the operator's own rendering,
// to know beforehand which engine every request must reach.
// It is a test instrument: it scores nothing, and it answers with an engine of another tenant when told to.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"strings"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// endpointAnnotation on the InferencePool is the address every request is sent to.
const endpointAnnotation = "forced-picker.lkhun9311.github.io/endpoint"

type picker struct {
	extprocv3.UnimplementedExternalProcessorServer
	target func(ctx context.Context) (string, error)
}

func (p *picker) Process(stream extprocv3.ExternalProcessor_ProcessServer) error {
	id := ""
	for {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		for _, h := range req.GetRequestHeaders().GetHeaders().GetHeaders() {
			if h.GetKey() == "x-request-id" {
				id = string(h.GetRawValue())
			}
		}
		if req.GetRequestBody().GetEndOfStream() {
			break
		}
	}
	to, err := p.target(stream.Context())
	if err != nil {
		return err
	}
	// The line names what was chosen before anything was sent there, in the keys llm-d's own log uses.
	line, _ := json.Marshal(map[string]string{"msg": "Request handled", "x-request-id": id, "endpoint": to})
	fmt.Println(string(line))
	pick := &extprocv3.HeadersResponse{Response: &extprocv3.CommonResponse{HeaderMutation: &extprocv3.HeaderMutation{
		SetHeaders: []*corev3.HeaderValueOption{
			{Header: &corev3.HeaderValue{Key: "x-gateway-destination-endpoint", RawValue: []byte(to)}},
		},
	}}}
	if err := stream.Send(&extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestHeaders{RequestHeaders: pick},
	}); err != nil {
		return err
	}
	for {
		if _, err := stream.Recv(); err != nil {
			return nil //nolint:nilerr // the gateway ending the stream is how every request ends
		}
	}
}

// flagValue reads --name=value from the arguments the operator renders for llm-d's picker.
// The other flags mean nothing here.
func flagValue(name string) string {
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
			return v
		}
	}
	return ""
}

func selfSigned() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	t := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, err
}

func run() error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	// The client's own limit of a few reads a second would make every request wait for its turn.
	cfg.QPS = -1
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	gvr := schema.GroupVersionResource{Group: flagValue("pool-group"), Version: "v1", Resource: "inferencepools"}
	pools := dyn.Resource(gvr).Namespace(flagValue("pool-namespace"))
	p := &picker{target: func(ctx context.Context) (string, error) {
		// Read for every request, so a change on the pool holds from the next one.
		pool, err := pools.Get(ctx, flagValue("pool-name"), metav1.GetOptions{})
		if err != nil {
			return "", err
		}
		return pool.GetAnnotations()[endpointAnnotation], nil
	}}
	cert, err := selfSigned()
	if err != nil {
		return err
	}
	hs := health.NewServer()
	for _, s := range []string{"liveness", "readiness"} {
		hs.SetServingStatus(s, healthpb.HealthCheckResponse_SERVING)
	}
	hsrv := grpc.NewServer()
	healthpb.RegisterHealthServer(hsrv, hs)
	hl, err := net.Listen("tcp", ":"+flagValue("grpc-health-port"))
	if err != nil {
		return err
	}
	go func() { log.Fatal(hsrv.Serve(hl)) }()
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2"},
		MinVersion:   tls.VersionTLS12,
	})))
	extprocv3.RegisterExternalProcessorServer(srv, p)
	l, err := net.Listen("tcp", ":9002")
	if err != nil {
		return err
	}
	return srv.Serve(l)
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
