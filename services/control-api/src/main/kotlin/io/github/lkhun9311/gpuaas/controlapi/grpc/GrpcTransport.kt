package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.grpc.InsecureServerCredentials
import io.grpc.ServerCredentials
import io.grpc.TlsServerCredentials
import io.grpc.util.AdvancedTlsX509KeyManager
import io.grpc.util.CertificateUtils
import java.net.InetAddress
import java.net.InetSocketAddress
import java.nio.file.Files
import java.nio.file.Path
import java.security.PrivateKey
import java.security.Signature
import java.security.cert.X509Certificate
import java.security.spec.InvalidKeySpecException
import java.time.Duration
import java.time.Instant
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import org.slf4j.LoggerFactory

/** How the gRPC port is reached: where it listens and what it proves its identity with. */
class GrpcTransport private constructor(
    val address: InetSocketAddress,
    val credentials: ServerCredentials,
    private val certificate: ServingCertificate?,
) : AutoCloseable {

    override fun close() {
        certificate?.close()
    }

    companion object {

        /**
         * TLS from the configured files, or plaintext when the settings ask for it by name.
         * With neither the port does not start, because serving plaintext instead would send every caller's
         * credential in the clear with nothing to show for it.
         */
        fun open(props: GrpcProperties): GrpcTransport {
            val tls = props.tls
            val configured = tls.certificateFile.isNotBlank() || tls.privateKeyFile.isNotBlank()
            if (props.plaintext) {
                check(!configured) {
                    "control-api.grpc.plaintext is on and control-api.grpc.tls names a certificate; set one of them"
                }
                // Loopback only, so that a local-development setting left on in a cluster is unreachable there instead
                // of quietly served.
                return GrpcTransport(
                    InetSocketAddress(InetAddress.getLoopbackAddress(), props.port), InsecureServerCredentials.create(), null,
                )
            }
            check(tls.certificateFile.isNotBlank() && tls.privateKeyFile.isNotBlank()) {
                "the gRPC port serves TLS and has no certificate: set control-api.grpc.tls.certificate-file and " +
                    "control-api.grpc.tls.private-key-file, or control-api.grpc.enabled=false to serve no gRPC, or " +
                    "control-api.grpc.plaintext=true for local development on the loopback address"
            }
            val certificate = ServingCertificate(Path.of(tls.certificateFile), Path.of(tls.privateKeyFile), tls.reloadInterval)
            val credentials = TlsServerCredentials.newBuilder().keyManager(certificate.keyManager).build()
            return GrpcTransport(InetSocketAddress(props.port), credentials, certificate)
        }
    }
}

/**
 * The serving certificate, read again every [interval] so that a rotated one is served without a restart.
 * Connections already open keep the certificate they were made with.
 *
 * The files are read by content and not by modification time, and a pair that does not belong together, or is outside
 * its dates, is not installed: the two files cannot be read at one instant, and a pair caught halfway through a rotation
 * would fail every handshake.
 */
class ServingCertificate(private val certificate: Path, private val privateKey: Path, interval: Duration) : AutoCloseable {

    private val log = LoggerFactory.getLogger(ServingCertificate::class.java)

    val keyManager = AdvancedTlsX509KeyManager()

    private var served: Pair<List<X509Certificate>, List<Byte>>? = null

    private val reloader = Executors.newSingleThreadScheduledExecutor { r ->
        Thread(r, "grpc-certificate-reload").apply { isDaemon = true }
    }

    init {
        // The first read throws, so a port with no usable certificate does not start.
        reload()
        reloader.scheduleWithFixedDelay(::tryReload, interval.toMillis(), interval.toMillis(), TimeUnit.MILLISECONDS)
    }

    private fun tryReload() {
        try {
            reload()
        } catch (e: Exception) {
            // The certificate served until now may still be good, so a bad file on disk does not take the port down.
            log.error("the gRPC certificate in {} was not reloaded; the previous one is still served", certificate, e)
        }
    }

    private fun reload() {
        val chain = Files.newInputStream(certificate).use { CertificateUtils.getX509Certificates(it) }
        check(chain.isNotEmpty()) { "$certificate holds no certificate" }
        val key = try {
            Files.newInputStream(privateKey).use { CertificateUtils.getPrivateKey(it) }
        } catch (e: InvalidKeySpecException) {
            // The parser's own message names neither the file nor the encoding, and PKCS#1 is cert-manager's default.
            throw IllegalStateException("$privateKey holds no PKCS#8 RSA or EC key", e)
        }
        // Both are compared, because a key replaced on its own leaves a pair that the next start would refuse.
        val pair = chain.toList() to key.encoded.toList()
        if (pair == served) {
            // Nothing on disk is wrong in itself, so only this line says that a renewal never came.
            if (Instant.now().isAfter(chain[0].notAfter.toInstant())) {
                log.error("the gRPC certificate in {} has expired at {} and clients refuse it", certificate, chain[0].notAfter)
            }
            return
        }
        check(belongs(key, chain[0])) { "$privateKey is not the key of the certificate in $certificate" }
        // Clients refuse a certificate outside its dates, and the one in service may still be within its own.
        chain[0].checkValidity()
        keyManager.updateIdentityCredentials(chain, key)
        served = pair
        log.info("serving gRPC with certificate {} valid until {}", chain[0].serialNumber.toString(16), chain[0].notAfter)
    }

    /** A signature made with the key verifies with the certificate only when the two are a pair. */
    private fun belongs(key: PrivateKey, cert: X509Certificate): Boolean {
        if (key.algorithm != cert.publicKey.algorithm) {
            return false
        }
        val probe = "control-api".toByteArray()
        val algorithm = if (key.algorithm == "EC") "SHA256withECDSA" else "SHA256with${key.algorithm}"
        val signature = Signature.getInstance(algorithm).run {
            initSign(key)
            update(probe)
            sign()
        }
        return Signature.getInstance(algorithm).run {
            initVerify(cert.publicKey)
            update(probe)
            verify(signature)
        }
    }

    override fun close() {
        reloader.shutdownNow()
    }
}
