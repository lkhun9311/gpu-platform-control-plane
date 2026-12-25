package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageServiceGrpcKt.UsageServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.getTenantUsageRequest
import io.github.lkhun9311.gpuaas.controlapi.release.grpc.releaseChannel
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.grpc.ManagedChannel
import io.grpc.Status
import io.grpc.StatusException
import io.grpc.netty.shaded.io.grpc.netty.NettyChannelBuilder
import java.util.concurrent.TimeUnit
import javax.net.ssl.SSLException
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.transaction.support.TransactionTemplate

/**
 * The port the Spring context starts, dialled by the release client's own channel.
 *
 * Mutations that turn this red: give releaseChannel a trust manager that checks the chain and not the name, or let
 * GrpcServerLifecycle serve plaintext when no plaintext was asked for.
 */
class GrpcTlsTest : PostgresTest() {

    @Autowired lateinit var lifecycle: GrpcServerLifecycle
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate

    @BeforeEach
    fun tenant() {
        if (tenants.find("team-a").isEmpty) {
            tx.executeWithoutResult { tenants.create(Caller("root", null, Role.ADMIN, null), "team-a", "team-a") }
        }
    }

    private fun target(port: Int = lifecycle.port) = "127.0.0.1:$port"

    /** One call that needs credentials and an answer, so OK means the whole path worked and not only a handshake. */
    private fun call(channel: ManagedChannel): Status = try {
        runBlocking {
            UsageServiceCoroutineStub(channel).withDeadlineAfter(10, TimeUnit.SECONDS)
                .getTenantUsage(getTenantUsageRequest { tenantId = "team-a" }, signedIn("alice"))
        }
        Status.OK
    } catch (e: StatusException) {
        e.status
    } finally {
        channel.shutdownNow()
    }

    private fun assertHandshakeRefused(status: Status, reason: String) {
        assertCode(status, Status.Code.UNAVAILABLE)
        val causes = generateSequence(status.cause) { it.cause }.toList()
        // UNAVAILABLE alone would also be a server that is not there.
        assertThat(causes).describedAs(status.toString()).anyMatch { it is SSLException }
        assertThat(causes.map { it.message ?: "" }).anyMatch { it.contains(reason) }
    }

    @Test
    fun aClientThatTrustsTheServingCaCompletesCalls() {
        assertCode(call(releaseChannel(target(), TestPki.caFile, TestPki.SERVER_NAME)), Status.Code.OK)
    }

    @Test
    fun aClientThatDoesNotTrustTheCaFailsTheHandshake() {
        assertHandshakeRefused(call(releaseChannel(target(), TestPki.otherCaFile, TestPki.SERVER_NAME)), "PKIX path")
    }

    @Test
    fun aClientThatExpectsAnotherNameFailsTheHandshake() {
        assertHandshakeRefused(call(releaseChannel(target(), TestPki.caFile, "billing.test")), "billing.test")
        // The address dialled is the name when none is given, and the certificate does not carry it.
        assertHandshakeRefused(call(releaseChannel(target(), TestPki.caFile, null)), "127.0.0.1")
    }

    @Test
    fun aPlaintextConnectionToTheDefaultConfigurationIsRefused() {
        val plaintext = NettyChannelBuilder.forTarget(target()).usePlaintext().build()
        assertCode(call(plaintext), Status.Code.UNAVAILABLE)
    }
}
