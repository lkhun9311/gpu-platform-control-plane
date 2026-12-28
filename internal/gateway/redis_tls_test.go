package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// redisServerCert is a certificate that signs itself, for the names a test container answers at, with its key, both in PEM.
func redisServerCert() (cert, key []byte) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "redis"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	Expect(err).NotTo(HaveOccurred())
	keyDER, err := x509.MarshalPKCS8PrivateKey(k)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// Both stores reach a Redis that speaks TLS only, and only with TLS.
// Mutations that turn this red: leave TLSConfig out of either store's client options.
var _ = Describe("the shared stores against a Redis that speaks TLS only", Ordered, func() {
	var addr string
	var trusted *tls.Config
	ctx := context.Background()

	BeforeAll(func() {
		cert, key := redisServerCert()
		file := func(content []byte, path string) testcontainers.ContainerFile {
			return testcontainers.ContainerFile{Reader: bytes.NewReader(content), ContainerFilePath: path, FileMode: 0o644}
		}
		c, err := testcontainers.Run(ctx, redisTestImage,
			testcontainers.WithFiles(file(cert, "/tls.crt"), file(key, "/tls.key")),
			testcontainers.WithCmd("redis-server", "--save", "", "--appendonly", "no", "--port", "0", "--tls-port", "6379",
				"--tls-cert-file", "/tls.crt", "--tls-key-file", "/tls.key", "--tls-ca-cert-file", "/tls.crt", "--tls-auth-clients", "no"),
			testcontainers.WithExposedPorts("6379/tcp"),
			testcontainers.WithWaitStrategy(wait.ForListeningPort("6379/tcp").WithStartupTimeout(60*time.Second)))
		Expect(err).NotTo(HaveOccurred(), "these specs need Docker to start Redis; they fail rather than skip without it")
		DeferCleanup(func() { Expect(testcontainers.TerminateContainer(c)).To(Succeed()) })
		addr, err = c.PortEndpoint(ctx, "6379/tcp", "")
		Expect(err).NotTo(HaveOccurred())
		roots := x509.NewCertPool()
		Expect(roots.AppendCertsFromPEM(cert)).To(BeTrue())
		trusted = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	})

	decide := func(cfg *tls.Config) error {
		l, err := newRedisLimiter(RedisRateLimitConfig{Addr: addr, KeyPrefix: uniquePrefix(), Timeout: 2 * time.Second,
			FailurePolicy: RedisFailureClosed, TLS: cfg})
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = l.Close() }()
		ok, _, err := l.Decide(ctx, "t", &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 1, Burst: 1})
		if err == nil {
			Expect(ok).To(BeTrue(), "the first request of a full bucket was refused")
		}
		return err
	}
	ping := func(cfg *tls.Config) error {
		r, err := newRedisInflight(RedisInflightConfig{Addr: addr, KeyPrefix: uniquePrefix(), Timeout: 2 * time.Second,
			LeaseTTL: 10 * time.Second, TLS: cfg})
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = r.Close() }()
		return r.client.Ping(ctx).Err()
	}

	It("decides over TLS and fails in plaintext or without the server's CA", func() {
		Expect(decide(trusted)).To(Succeed())
		Expect(decide(nil)).NotTo(Succeed(), "a plaintext connection reached a server that speaks TLS only")
		Expect(decide(&tls.Config{MinVersion: tls.VersionTLS12})).NotTo(Succeed(), "a certificate of an unknown CA was accepted")
	})

	It("counts in-flight requests over the same kind of connection", func() {
		Expect(ping(trusted)).To(Succeed())
		Expect(ping(nil)).NotTo(Succeed(), "a plaintext connection reached a server that speaks TLS only")
	})
})
