package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.github.lkhun9311.gpuaas.controlapi.config.TokenProperties
import io.github.lkhun9311.gpuaas.controlapi.release.grpc.releaseChannel
import io.github.lkhun9311.gpuaas.controlapi.security.TokenCallers
import io.grpc.CallOptions
import io.grpc.ManagedChannel
import io.grpc.MethodDescriptor
import io.grpc.Status
import io.grpc.StatusRuntimeException
import io.grpc.netty.shaded.io.grpc.netty.NettyChannelBuilder
import io.grpc.stub.ClientCalls
import java.io.ByteArrayInputStream
import java.io.InputStream
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.NetworkInterface
import java.net.Socket
import java.nio.file.Files
import java.nio.file.Path
import java.security.cert.CertificateException
import java.security.cert.X509Certificate
import java.time.Duration
import java.util.concurrent.TimeUnit
import javax.net.ssl.SSLContext
import javax.net.ssl.SSLSocket
import javax.net.ssl.X509TrustManager
import okhttp3.tls.HeldCertificate
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.extension.ExtendWith
import org.junit.jupiter.api.io.TempDir
import org.springframework.boot.test.system.CapturedOutput
import org.springframework.boot.test.system.OutputCaptureExtension

/**
 * What the port does with each transport setting, on a server with no services: a call it answers UNIMPLEMENTED got
 * through the transport.
 *
 * Mutations that turn this red: serve plaintext when no certificate is set, bind plaintext to every address, install a
 * pair without comparing key and certificate or without checking its dates, or let a failed reload end the reloading.
 */
@ExtendWith(OutputCaptureExtension::class)
class GrpcTransportTest {

    @TempDir
    lateinit var dir: Path

    private var running: GrpcServerLifecycle? = null

    @AfterEach
    fun stop() {
        running?.stop()
    }

    private fun lifecycle(props: GrpcProperties) =
        GrpcServerLifecycle(GrpcServices(emptyList(), CallAuthInterceptor(TokenCallers(TokenProperties(null)), null)), props)

    private fun start(props: GrpcProperties): GrpcServerLifecycle = lifecycle(props).also {
        it.start()
        running = it
    }

    private fun tls(at: Path = dir, reload: Duration = Duration.ofMillis(50)) =
        GrpcProperties.Tls(at.resolve("tls.crt").toString(), at.resolve("tls.key").toString(), reload)

    private fun statusOver(channel: ManagedChannel): Status.Code = try {
        ClientCalls.blockingUnaryCall(channel, PROBE, CallOptions.DEFAULT.withDeadlineAfter(10, TimeUnit.SECONDS), ByteArray(0))
        Status.Code.OK
    } catch (e: StatusRuntimeException) {
        e.status.code
    } finally {
        channel.shutdownNow()
    }

    private fun trusted(port: Int) = releaseChannel("127.0.0.1:$port", TestPki.caFile, TestPki.SERVER_NAME)

    private fun plaintext(port: Int) = NettyChannelBuilder.forAddress("127.0.0.1", port).usePlaintext().build()

    /** The certificate a new connection is shown, read without judging it. */
    private fun shown(port: Int): X509Certificate {
        val any = object : X509TrustManager {
            override fun checkClientTrusted(chain: Array<X509Certificate>, authType: String) = Unit
            override fun checkServerTrusted(chain: Array<X509Certificate>, authType: String) = Unit
            override fun getAcceptedIssuers(): Array<X509Certificate> = emptyArray()
        }
        val context = SSLContext.getInstance("TLS").apply { init(null, arrayOf(any), null) }
        return (context.socketFactory.createSocket("127.0.0.1", port) as SSLSocket).use {
            it.startHandshake()
            it.session.peerCertificates[0] as X509Certificate
        }
    }

    private fun awaitShown(port: Int, want: X509Certificate) {
        val until = System.nanoTime() + TimeUnit.SECONDS.toNanos(10)
        while (shown(port) != want && System.nanoTime() < until) {
            Thread.sleep(20)
        }
        assertThat(shown(port)).isEqualTo(want)
    }

    @Test
    fun withoutACertificateThePortDoesNotStart() {
        val defaults = lifecycle(GrpcProperties(port = 0))
        assertThatThrownBy { defaults.start() }.isInstanceOf(IllegalStateException::class.java)
            .hasMessageContaining("tls.certificate-file").hasMessageContaining("plaintext=true")
        assertThat(defaults.isRunning).isFalse()
        // Half a pair is not a certificate either.
        assertThatThrownBy { lifecycle(GrpcProperties(port = 0, tls = GrpcProperties.Tls("/tls.crt"))).start() }
            .isInstanceOf(IllegalStateException::class.java).hasMessageContaining("private-key-file")
    }

    @Test
    fun plaintextBesideACertificateIsRefusedRatherThanChosen() {
        TestPki.write(dir, TestPki.issue())
        assertThatThrownBy { lifecycle(GrpcProperties(port = 0, plaintext = true, tls = tls())).start() }
            .isInstanceOf(IllegalStateException::class.java).hasMessageContaining("set one of them")
    }

    /** On a port other Pods reach, a password setting left on would be a second way in that nobody rotates. */
    @Test
    fun passwordsAreAcceptedOnTheLoopbackPortOnly() {
        assertThatThrownBy { GrpcProperties(basicAuth = true) }
            .isInstanceOf(IllegalArgumentException::class.java).hasMessageContaining("plaintext")
        assertThat(GrpcProperties(basicAuth = true, plaintext = true).basicAuth).isTrue()
    }

    /** The development setting serves this machine and nobody else, which the TLS port beside it shows is a choice. */
    @Test
    fun plaintextIsServedOnTheLoopbackAddressOnly(output: CapturedOutput) {
        val outside = NetworkInterface.networkInterfaces().flatMap { it.inetAddresses() }
            .filter { !it.isLoopbackAddress && !it.isLinkLocalAddress }.findFirst().orElseThrow()
        val dev = start(GrpcProperties(port = 0, plaintext = true))
        assertThat(statusOver(plaintext(dev.port))).isEqualTo(Status.Code.UNIMPLEMENTED)
        assertThat(connects(outside, dev.port)).describedAs("plaintext reached at $outside").isFalse()
        assertThat(output.all.lines()).anyMatch { it.contains("WARN") && it.contains("in plaintext") }
        dev.stop()

        TestPki.write(dir, TestPki.issue())
        assertThat(connects(outside, start(GrpcProperties(port = 0, tls = tls())).port)).isTrue()
    }

    private fun connects(address: InetAddress, port: Int): Boolean = try {
        Socket().use { it.connect(InetSocketAddress(address, port), 2_000) }
        true
    } catch (e: java.io.IOException) {
        false
    }

    @Test
    fun aRotatedCertificateIsServedWithoutARestart() {
        val first = TestPki.issue()
        TestPki.write(dir, first)
        val port = start(GrpcProperties(port = 0, tls = tls())).port
        assertThat(shown(port)).isEqualTo(first.certificate)
        val second = TestPki.issue()
        TestPki.write(dir, second)
        awaitShown(port, second.certificate)
        assertThat(statusOver(trusted(port))).isEqualTo(Status.Code.UNIMPLEMENTED)
    }

    /** Neither a file that is no certificate nor a pair that does not match replaces the one in service. */
    @Test
    fun aBrokenRotationLeavesThePreviousCertificateInService() {
        val first = TestPki.issue()
        TestPki.write(dir, first)
        val port = start(GrpcProperties(port = 0, tls = tls())).port

        TestPki.write(dir, TestPki.issue(), key = TestPki.issue())
        Thread.sleep(500)
        assertThat(shown(port)).isEqualTo(first.certificate)
        Files.writeString(dir.resolve("tls.crt"), "not a certificate")
        Thread.sleep(500)
        assertThat(shown(port)).isEqualTo(first.certificate)
        assertThat(statusOver(trusted(port))).isEqualTo(Status.Code.UNIMPLEMENTED)

        // The reloading survived both, so the repaired files are picked up.
        val repaired = TestPki.issue()
        TestPki.write(dir, repaired)
        awaitShown(port, repaired.certificate)
    }

    /** Every client would refuse either one, while the certificate in service still works. */
    @Test
    fun aCertificateOutsideItsValidityIsNotServed() {
        for (age in listOf(Duration.ofDays(2), Duration.ofHours(-1))) {
            val good = TestPki.issue()
            TestPki.write(dir, good)
            val server = start(GrpcProperties(port = 0, tls = tls()))
            TestPki.write(dir, TestPki.issue(age))
            Thread.sleep(500)
            assertThat(shown(server.port)).describedAs("certificate of age $age").isEqualTo(good.certificate)
            server.stop()
            assertThatThrownBy { lifecycle(GrpcProperties(port = 0, tls = tls())).start() }.describedAs("certificate of age $age")
                .isInstanceOf(CertificateException::class.java)
        }
    }

    /** The port goes on with the key it holds, and the next start would fail, so the log has to say it before then. */
    @Test
    fun aKeyReplacedOnItsOwnIsReported(output: CapturedOutput) {
        val cert = TestPki.issue()
        TestPki.write(dir, cert)
        // Named by this test's own folder, because the reload thread of an earlier test's server can still write to the captured output.
        val refused = "${dir.resolve("tls.crt")} was not reloaded"
        val port = start(GrpcProperties(port = 0, tls = tls())).port
        Thread.sleep(500)
        assertThat(output.all).doesNotContain(refused)
        TestPki.write(dir, cert, key = TestPki.issue())
        Thread.sleep(500)
        assertThat(output.all).contains(refused)
        assertThat(statusOver(trusted(port))).isEqualTo(Status.Code.UNIMPLEMENTED)
    }

    /** Nothing replaced it, so no reload fails, and the clients' handshakes would be the only sign of it. */
    @Test
    fun aCertificateThatExpiresInServiceIsReported(output: CapturedOutput) {
        TestPki.write(dir, TestPki.issue(Duration.ofDays(1).minusSeconds(3)))
        start(GrpcProperties(port = 0, tls = tls()))
        assertThat(output.all).doesNotContain("has expired")
        val until = System.nanoTime() + TimeUnit.SECONDS.toNanos(10)
        while (!output.all.contains("has expired") && System.nanoTime() < until) {
            Thread.sleep(50)
        }
        assertThat(output.all.lines()).anyMatch { it.contains("ERROR") && it.contains("has expired") }
    }

    /**
     * The floor is the gRPC library's, and an upgrade must not lower it unseen.
     * The hello is written by hand because a JDK client refuses to offer TLS 1.1 and would fail without the server.
     */
    @Test
    fun tlsBelow12IsRefused() {
        TestPki.write(dir, TestPki.issue())
        val port = start(GrpcProperties(port = 0, tls = tls())).port
        assertThat(answerToHello(port, minor = 3)).describedAs("the same hello at TLS 1.2").startsWith(HANDSHAKE)
        val refusal = answerToHello(port, minor = 2)
        assertThat(refusal).startsWith(ALERT)
        // Fatal, protocol_version.
        assertThat(refusal.takeLast(2)).isEqualTo(listOf(2, 70))
    }

    /** The first seven bytes the port answers to a hello whose highest version is 3.[minor]. */
    private fun answerToHello(port: Int, minor: Int): List<Int> {
        fun u16(v: Int) = byteArrayOf((v shr 8).toByte(), v.toByte())
        fun ext(type: Int, body: ByteArray) = u16(type) + u16(body.size) + body
        // ECDHE-ECDSA with AES-128-GCM for 1.2 and with AES-128-CBC-SHA for 1.1, so neither lacks a cipher of its version.
        val ciphers = u16(0xc02b) + u16(0xc009)
        val extensions = ext(10, u16(2) + u16(23)) + ext(11, byteArrayOf(1, 0)) + ext(13, u16(2) + u16(0x0403))
        val hello = byteArrayOf(3, minor.toByte()) + ByteArray(32) { 7 } + byteArrayOf(0) + u16(ciphers.size) + ciphers +
            byteArrayOf(1, 0) + u16(extensions.size) + extensions
        val handshake = byteArrayOf(1, 0) + u16(hello.size) + hello
        return Socket("127.0.0.1", port).use {
            it.soTimeout = 10_000
            it.getOutputStream().write(byteArrayOf(22, 3, 1) + u16(handshake.size) + handshake)
            it.getInputStream().readNBytes(7).map { b -> b.toInt() and 0xff }
        }
    }

    @Test
    fun anUnusablePairStopsTheStart() {
        TestPki.write(dir, TestPki.issue(), key = TestPki.issue())
        assertThatThrownBy { lifecycle(GrpcProperties(port = 0, tls = tls())).start() }
            .isInstanceOf(IllegalStateException::class.java).hasMessageContaining("is not the key of the certificate")
        // PKCS#1 is what cert-manager writes unless told otherwise, so the refusal has to say what to change.
        val rsa = HeldCertificate.Builder().rsa2048().addSubjectAlternativeName(TestPki.SERVER_NAME).build()
        Files.writeString(dir.resolve("tls.crt"), rsa.certificatePem())
        Files.writeString(dir.resolve("tls.key"), rsa.privateKeyPkcs1Pem())
        assertThatThrownBy { lifecycle(GrpcProperties(port = 0, tls = tls())).start() }
            .hasMessageContaining("tls.key").hasMessageContaining("PKCS#8")
        // The same RSA key in PKCS#8 is served, so the refusal was the encoding's.
        Files.writeString(dir.resolve("tls.key"), rsa.privateKeyPkcs8Pem())
        assertThat(shown(start(GrpcProperties(port = 0, tls = tls())).port)).isEqualTo(rsa.certificate)
    }

    private companion object {
        const val ALERT = 21
        const val HANDSHAKE = 22

        val BYTES = object : MethodDescriptor.Marshaller<ByteArray> {
            override fun stream(value: ByteArray): InputStream = ByteArrayInputStream(value)
            override fun parse(stream: InputStream): ByteArray = stream.readAllBytes()
        }

        val PROBE: MethodDescriptor<ByteArray, ByteArray> = MethodDescriptor.newBuilder(BYTES, BYTES)
            .setType(MethodDescriptor.MethodType.UNARY).setFullMethodName("probe.Probe/Probe").build()
    }
}
