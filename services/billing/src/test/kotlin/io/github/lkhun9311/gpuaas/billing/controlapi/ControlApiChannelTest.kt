package io.github.lkhun9311.gpuaas.billing.controlapi

import io.github.lkhun9311.gpuaas.billing.batch.FakeControlApi
import io.github.lkhun9311.gpuaas.billing.batch.RequireCredential
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.grpc.Attributes
import io.grpc.EquivalentAddressGroup
import io.grpc.InsecureServerCredentials
import io.grpc.NameResolver
import io.grpc.NameResolverProvider
import io.grpc.NameResolverRegistry
import io.grpc.Server
import io.grpc.ServerCredentials
import io.grpc.ServerInterceptors
import io.grpc.Status
import io.grpc.StatusOr
import io.grpc.StatusRuntimeException
import io.grpc.TlsServerCredentials
import io.grpc.netty.shaded.io.grpc.netty.NettyServerBuilder
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.NetworkInterface
import java.net.URI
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

    private val required = RequireCredential("Bearer signed")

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
        // Every address, as the control API's TLS port listens, so whichever one the client tries last answers it.
        val s = NettyServerBuilder.forPort(0, credentials)
            .addService(ServerInterceptors.intercept(FakeControlApi(), required)).build().start()
        server = s
        return "$BOTH_LOOPBACKS:///localhost:${s.port}"
    }

    private fun props(target: String, caFile: String = "", plaintext: Boolean = false) = BillingProperties(
        controlApi = BillingProperties.ControlApi(
            target, callDeadline = Duration.ofSeconds(10), caFile = caFile, plaintext = plaintext,
            tokenFile = pem("signed-token", "signed\n"),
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
        assertThatThrownBy { read(props(target, pem("ca.crt", ca.certificatePem()))) }
            .isInstanceOf(StatusRuntimeException::class.java).hasMessageStartingWith("UNAVAILABLE")
        assertThat(read(props(target, plaintext = true)).totals.requests).isZero()
    }

    /** A run that would fail at its first call says at startup which setting is missing instead. */
    @Test
    fun withoutACaBillingDoesNotStart() {
        assertThatThrownBy { ControlApiChannelConfig().controlApiChannel(props("dns:///localhost:1")) }
            .isInstanceOf(IllegalArgumentException::class.java)
            .hasMessageContaining("billing.control-api.ca-file").hasMessageContaining("plaintext=true")
        val empty = pem("empty.crt", "")
        assertThatThrownBy { ControlApiChannelConfig().controlApiChannel(props("dns:///localhost:1", empty)) }
            .hasMessageContaining("empty.crt")
        assertThatThrownBy { ControlApiChannelConfig().controlApiChannel(props("dns:///localhost:1", "$dir/none.crt")) }
            .hasMessageContaining("none.crt")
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

    /** The control API takes no password over TLS, so the nightly run would learn at its first call what is known now. */
    @Test
    fun withoutATokenBillingDoesNotStartOverTls() {
        val caFile = pem("ca.crt", ca.certificatePem())
        for (password in listOf("", "pw")) {
            val api = BillingProperties.ControlApi("dns:///localhost:1", "billing", password, caFile = caFile)
            assertThatThrownBy { ControlApiChannelConfig().controlApiChannel(BillingProperties(controlApi = api)).shutdownNow() }
                .isInstanceOf(IllegalArgumentException::class.java).hasMessageContaining("BILLING_CONTROL_API_TOKEN_FILE")
        }
    }

    private companion object {
        const val BOTH_LOOPBACKS = "both-loopbacks"

        /**
         * Resolves to 127.0.0.1 and then ::1, whatever this machine's hosts file gives localhost.
         * A channel tries every address and reports the last one's error, so a server on the first alone turned a
         * refused handshake into a refused connection, and only on machines that name both.
         */
        val RESOLVER = object : NameResolverProvider() {
            override fun isAvailable() = true
            // Below the DNS resolver, so no other test's target lands here.
            override fun priority() = 1
            override fun getDefaultScheme() = BOTH_LOOPBACKS
            override fun newNameResolver(target: URI, args: NameResolver.Args): NameResolver? {
                if (target.scheme != BOTH_LOOPBACKS) return null
                val authority = target.path.removePrefix("/")
                val port = authority.substringAfterLast(':').toInt()
                // A machine without IPv6 has no second address to try.
                val addresses = listOf("127.0.0.1", "::1").map(InetAddress::getByName)
                    .filter { NetworkInterface.getByInetAddress(it) != null }
                return object : NameResolver() {
                    override fun getServiceAuthority() = authority
                    override fun shutdown() = Unit
                    override fun start(listener: Listener2) = listener.onResult(
                        ResolutionResult.newBuilder().setAttributes(Attributes.EMPTY).setAddressesOrError(
                            StatusOr.fromValue(addresses.map { EquivalentAddressGroup(InetSocketAddress(it, port)) }),
                        ).build(),
                    )
                }
            }
        }

        init {
            NameResolverRegistry.getDefaultRegistry().register(RESOLVER)
        }
    }
}
