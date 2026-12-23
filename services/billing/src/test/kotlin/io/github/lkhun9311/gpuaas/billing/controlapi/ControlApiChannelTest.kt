package io.github.lkhun9311.gpuaas.billing.controlapi

import io.github.lkhun9311.gpuaas.billing.batch.FakeControlApi
import io.github.lkhun9311.gpuaas.billing.batch.RequireCredential
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.grpc.InsecureServerCredentials
import io.grpc.Server
import io.grpc.ServerCredentials
import io.grpc.ServerInterceptors
import io.grpc.Status
import io.grpc.StatusRuntimeException
import io.grpc.TlsServerCredentials
import io.grpc.netty.shaded.io.grpc.netty.NettyServerBuilder
import java.net.InetSocketAddress
import java.nio.file.Files
import java.nio.file.Path
import java.time.Duration
import java.time.Instant
import javax.net.ssl.SSLException
import okhttp3.tls.HeldCertificate
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.io.TempDir

/**
 * The production channel against a control API on a real port, which the in-process channel of the other tests skips.
 *
 * Mutations that turn this red: give the channel a trust manager that checks the chain and not the name, or build it
 * with InsecureChannelCredentials whatever the settings say.
 */
class ControlApiChannelTest {

    @TempDir
    lateinit var dir: Path

    private var server: Server? = null

    private val required = RequireCredential()

    @AfterEach
    fun stop() {
        server?.shutdownNow()
    }

    private val ca = authority()

    private fun authority() = HeldCertificate.Builder().commonName("a test CA").certificateAuthority(0).build()

    private fun pem(name: String, content: String): String = Files.writeString(dir.resolve(name), content).toString()

    /** A control API whose certificate names [name], and the target billing dials it at. */
    private fun serve(name: String): String {
        val cert = HeldCertificate.Builder().addSubjectAlternativeName(name).signedBy(ca).build()
        return serve(
            TlsServerCredentials.create(
                Path.of(pem("tls.crt", cert.certificatePem())).toFile(),
                Path.of(pem("tls.key", cert.privateKeyPkcs8Pem())).toFile(),
            ),
        )
    }

    private fun serve(credentials: ServerCredentials): String {
        val s = NettyServerBuilder.forAddress(InetSocketAddress("127.0.0.1", 0), credentials)
            .addService(ServerInterceptors.intercept(FakeControlApi(), required)).build().start()
        server = s
        return "dns:///localhost:${s.port}"
    }

    private fun props(target: String, caFile: String = "", plaintext: Boolean = false) = BillingProperties(
        controlApi = BillingProperties.ControlApi(
            target, FakeControlApi.USER, FakeControlApi.PASSWORD, callDeadline = Duration.ofSeconds(10),
            caFile = caFile, plaintext = plaintext,
        ),
    )

    private fun read(props: BillingProperties): MeteredTotals {
        val channel = ControlApiChannelConfig().controlApiChannel(props)
        try {
            val from = Instant.parse("2026-11-01T00:00:00Z")
            return ControlApiUsage(channel, props).totals(InvoiceKey("team-a", from, from.plusSeconds(86_400)))
        } finally {
            channel.shutdownNow()
        }
    }

    private fun assertHandshakeRefused(props: BillingProperties, reason: String) {
        val e = org.junit.jupiter.api.assertThrows<StatusRuntimeException> { read(props) }
        assertThat(e.status.code).isEqualTo(Status.Code.UNAVAILABLE)
        val causes = generateSequence(e.cause) { it.cause }.toList()
        assertThat(causes).describedAs(e.toString()).anyMatch { it is SSLException }
        assertThat(causes.map { it.message ?: "" }).anyMatch { it.contains(reason) }
    }

    @Test
    fun aTrustedControlApiIsReadOverTls() {
        val target = serve("localhost")
        assertThat(read(props(target, pem("ca.crt", ca.certificatePem()))).totals.requests).isZero()
    }

    @Test
    fun aControlApiSignedByAnotherCaIsRefused() {
        val target = serve("localhost")
        assertHandshakeRefused(props(target, pem("other.crt", authority().certificatePem())), "PKIX path")
        // Without a CA file the JVM's trust store decides, and it does not know a private CA.
        assertHandshakeRefused(props(target), "PKIX path")
    }

    @Test
    fun aControlApiWithAnotherNameIsRefused() {
        val target = serve("elsewhere.test")
        assertHandshakeRefused(props(target, pem("ca.crt", ca.certificatePem())), "localhost")
    }

    /** The setting is explicit: the same server is refused until plaintext is asked for. */
    @Test
    fun plaintextIsSpokenOnlyWhenAskedFor() {
        val target = serve(InsecureServerCredentials.create())
        assertThatThrownBy { read(props(target)) }.isInstanceOf(StatusRuntimeException::class.java)
            .hasMessageStartingWith("UNAVAILABLE")
        assertThat(read(props(target, plaintext = true)).totals.requests).isZero()
    }

    @Test
    fun plaintextBesideACaIsRefusedRatherThanChosen() {
        assertThatThrownBy { read(props("dns:///localhost:1", "/ca.crt", plaintext = true)) }
            .isInstanceOf(IllegalArgumentException::class.java).hasMessageContaining("plaintext")
    }

    /** The kubelet replaces a projected token in place, so a run longer than one token's life must send the new one. */
    @Test
    fun theTokenIsReadForEveryCall() {
        val target = serve("localhost")
        val token = pem("token", "first\n")
        val api = BillingProperties.ControlApi(target, caFile = pem("ca.crt", ca.certificatePem()), tokenFile = token)
        val props = BillingProperties(controlApi = api)
        val channel = ControlApiChannelConfig().controlApiChannel(props)
        try {
            val usage = ControlApiUsage(channel, props)
            val from = Instant.parse("2026-11-01T00:00:00Z")
            val key = InvoiceKey("team-a", from, from.plusSeconds(86_400))
            required.expected = "Bearer first"
            assertThat(usage.totals(key).totals.requests).isZero()
            required.expected = "Bearer second"
            pem("token", "second\n")
            assertThat(usage.totals(key).totals.requests).isZero()
            assertThat(usage.open(key).use { it.hasNext() }).isFalse()
        } finally {
            channel.shutdownNow()
        }
    }

    @Test
    fun aTokenBesideAPasswordIsRefusedRatherThanChosen() {
        assertThatThrownBy { BillingProperties.ControlApi("dns:///localhost:1", "billing", "pw", tokenFile = "/token") }
            .isInstanceOf(IllegalArgumentException::class.java).hasMessageContaining("token-file")
    }
}
