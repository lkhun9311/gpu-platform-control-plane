package io.github.lkhun9311.gpuaas.controlapi.key.grpc

import com.zaxxer.hikari.HikariDataSource
import io.github.lkhun9311.gpuaas.controlapi.grpc.AUTHORIZATION
import io.github.lkhun9311.gpuaas.controlapi.grpc.DomainCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcProperties
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServerLifecycle
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.TestPki
import io.github.lkhun9311.gpuaas.controlapi.grpc.assertCode
import io.github.lkhun9311.gpuaas.controlapi.grpc.forged
import io.github.lkhun9311.gpuaas.controlapi.grpc.signedIn
import io.github.lkhun9311.gpuaas.controlapi.grpc.statusOf

import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.KeyServiceGrpcKt.KeyServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.resolveKeyRequest
import io.github.lkhun9311.gpuaas.controlapi.key.ApiKey
import io.github.lkhun9311.gpuaas.controlapi.key.port.ResolveKeyUseCase
import io.github.lkhun9311.gpuaas.controlapi.release.grpc.releaseChannel
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import io.grpc.Metadata
import io.grpc.Status
import java.time.Duration
import java.util.concurrent.CountDownLatch
import javax.sql.DataSource
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post
import org.springframework.transaction.PlatformTransactionManager
import org.springframework.transaction.support.TransactionTemplate

/**
 * KeyService.ResolveKey over an in-process server, against the suite's Postgres.
 *
 * Mutations that turn this red: drop the Access.canReadKeys check from ApiKeyService.resolve, map NotFoundException
 * to anything but NOT_FOUND in toStatus, run the domain call with withContext(Dispatchers.IO) in place of
 * runInterruptible, or drop the statement_timeout DomainCalls sets.
 */
@AutoConfigureMockMvc
class KeyGrpcTest : PostgresTest() {

    @Autowired lateinit var grpc: GrpcServices
    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var json: ObjectMapper
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate
    @Autowired lateinit var props: GrpcProperties
    @Autowired lateinit var lifecycle: GrpcServerLifecycle
    @Autowired lateinit var txManager: PlatformTransactionManager
    @Autowired lateinit var jdbcClient: JdbcClient
    @Autowired lateinit var dataSource: DataSource
    @Autowired lateinit var resolving: ResolveKeyUseCase

    private fun calls(cap: Duration) =
        DomainCalls(TransactionTemplate(txManager).apply { isReadOnly = true }, jdbcClient, cap)

    private fun activeConnections() = dataSource.unwrap(HikariDataSource::class.java).hikariPoolMXBean.activeConnections

    /**
     * Holds an ACCESS EXCLUSIVE lock on api_keys from a pooled connection of its own, so the resolve query really
     * stalls in Postgres, then releases it.
     */
    private fun <T> withApiKeysLocked(body: (java.sql.Connection) -> T): T {
        val lock = dataSource.connection
        try {
            lock.autoCommit = false
            lock.createStatement().use { it.execute("LOCK TABLE api_keys IN ACCESS EXCLUSIVE MODE") }
            return body(lock)
        } finally {
            lock.rollback()
            lock.close()
        }
    }

    /** Backends still running the resolve query, seen from the lock holder's connection. */
    private fun stalledResolves(lock: java.sql.Connection): Int = lock.createStatement().use { st ->
        st.executeQuery(
            "SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND pid <> pg_backend_pid() " +
                "AND query LIKE '%FROM api_keys WHERE key_hash%'",
        ).use { rs ->
            rs.next()
            rs.getInt(1)
        }
    }

    private fun awaitConnectionsBackTo(baseline: Int): Int {
        val until = System.nanoTime() + TimeUnit.SECONDS.toNanos(3)
        while (activeConnections() > baseline && System.nanoTime() < until) {
            Thread.sleep(20)
        }
        return activeConnections()
    }

    private lateinit var server: InProcessGrpc
    private lateinit var stub: KeyServiceCoroutineStub

    @BeforeEach
    fun start() {
        for (t in listOf("team-a", "team-b")) {
            if (tenants.find(t).isEmpty) {
                tx.executeWithoutResult { tenants.create(ROOT, t, t) }
            }
        }
        server = InProcessGrpc(grpc)
        stub = KeyServiceCoroutineStub(server.channel)
    }

    @AfterEach
    fun stop() = server.close()

    /** Issues a key through REST, as a client would hold it, and returns (id, secret). */
    private fun issue(user: String, tenant: String): Pair<String, String> {
        val body = mvc.perform(post("/api/v1/tenants/$tenant/keys").with(httpBasic(user, "$user-pw")))
            .andReturn().response.contentAsString
        val node = json.readTree(body)
        return node["key"]["id"].asText() to node["secret"].asText()
    }

    private fun resolve(secret: String, headers: Metadata = signedIn("alice")) =
        runBlocking { stub.resolveKey(resolveKeyRequest { this.secret = secret }, headers) }

    /** The gRPC answer for a key is the REST listing's answer for the same key, field by field. */
    @Test
    fun resolvesAnActiveKeyAsTheRestListingDescribesIt() {
        val (id, secret) = issue("alice", "team-a")
        val resolved = resolve(secret)

        val listing = json.readTree(
            mvc.perform(get("/api/v1/tenants/team-a/keys").with(httpBasic("alice", "alice-pw")))
                .andReturn().response.contentAsString,
        )
        val rest = listing.first { it["id"].asText() == id }
        assertThat(resolved.keyId).isEqualTo(id)
        assertThat(resolved.tenantId).isEqualTo(rest["tenantId"].asText()).isEqualTo("team-a")
        assertThat(resolved.scopesList).containsExactlyElementsOf(rest["scopes"].map { it.asText() })
        assertThat(resolved.version).isEqualTo(rest["version"].asInt())
        assertThat(resolved.keyPrefix).isEqualTo(rest["keyPrefix"].asText())
        // Both answers now come from one row mapping, so their agreement alone would pass a column mapped wrongly in
        // both; the prefix is checked against the secret itself.
        assertThat(resolved.keyPrefix).isEqualTo(secret.substring(0, 10))
        assertThat(rest["status"].asText()).isEqualTo("active")
    }

    @Test
    fun refusesACallWithoutOrWithWrongCredentials() {
        val (_, secret) = issue("alice", "team-a")
        assertCode(statusOf { resolve(secret, Metadata()) }, Status.Code.UNAUTHENTICATED)
        assertCode(statusOf { resolve(secret, forged("alice")) }, Status.Code.UNAUTHENTICATED)
        assertCode(statusOf { resolve(secret, signedIn("nobody")) }, Status.Code.PERMISSION_DENIED)
        val notBasic = Metadata().apply { put(AUTHORIZATION, "Bearer $secret") }
        assertCode(statusOf { resolve(secret, notBasic) }, Status.Code.UNAUTHENTICATED)
    }

    @Test
    fun anUnknownKeyIsNotFound() {
        assertCode(statusOf { resolve("gpk_never-issued") }, Status.Code.NOT_FOUND)
        assertCode(statusOf { resolve("") }, Status.Code.NOT_FOUND)
    }

    /** A revoked key is refused, so a caller that never reads a status field still cannot accept it. */
    @Test
    fun aRevokedKeyIsFailedPrecondition() {
        val (id, secret) = issue("alice", "team-a")
        mvc.perform(post("/api/v1/tenants/team-a/keys/$id/revoke").with(httpBasic("alice", "alice-pw")))
        assertCode(statusOf { resolve(secret) }, Status.Code.FAILED_PRECONDITION)
    }

    /**
     * Another tenant's key is NOT_FOUND, active or revoked, so a tenant-bound caller learns nothing about it.
     * An admin may resolve any tenant's key, as it may read any tenant over REST.
     */
    @Test
    fun anotherTenantsKeyIsAsAbsentAsAnUnknownOne() {
        val (id, secret) = issue("alice", "team-a")
        assertCode(statusOf { resolve(secret, signedIn("bob")) }, Status.Code.NOT_FOUND)
        assertThat(resolve(secret, signedIn("root")).tenantId).isEqualTo("team-a")
        mvc.perform(post("/api/v1/tenants/team-a/keys/$id/revoke").with(httpBasic("alice", "alice-pw")))
        assertCode(statusOf { resolve(secret, signedIn("bob")) }, Status.Code.NOT_FOUND)
    }

    /** The usage-reader reads every tenant's usage but no tenant's keys, so a real key is as absent to it as any. */
    @Test
    fun theUsageReaderResolvesNoKey() {
        val (_, secret) = issue("alice", "team-a")
        assertCode(statusOf { resolve(secret, signedIn("billing")) }, Status.Code.NOT_FOUND)
    }

    /** A client deadline ends the call and interrupts the worker, rather than leaving it to finish for no one. */
    @Test
    fun aClientDeadlineEndsTheCallAndInterruptsTheWorker() {
        val (_, secret) = issue("alice", "team-a")
        val slow = SlowKeys()
        InProcessGrpc(GrpcServices(listOf(KeyGrpcService(slow, calls(props.maxCallDuration))), grpc.auth)).use { s ->
            val status = statusOf {
                runBlocking {
                    KeyServiceCoroutineStub(s.channel).withDeadlineAfter(200, TimeUnit.MILLISECONDS)
                        .resolveKey(resolveKeyRequest { this.secret = secret }, signedIn("alice"))
                }
            }
            assertCode(status, Status.Code.DEADLINE_EXCEEDED)
            assertThat(slow.interrupted.await(5, TimeUnit.SECONDS)).describedAs("worker interrupted").isTrue()
        }
    }

    /** A caller that sets no deadline still gets an answer when the server's own cap runs out. */
    @Test
    fun theServerCapsACallThatSetNoDeadline() {
        val (_, secret) = issue("alice", "team-a")
        val slow = SlowKeys()
        InProcessGrpc(GrpcServices(listOf(KeyGrpcService(slow, calls(Duration.ofMillis(200)))), grpc.auth)).use { s ->
            val status = statusOf {
                runBlocking {
                    KeyServiceCoroutineStub(s.channel)
                        .resolveKey(resolveKeyRequest { this.secret = secret }, signedIn("alice"))
                }
            }
            assertCode(status, Status.Code.DEADLINE_EXCEEDED)
            assertThat(slow.interrupted.await(5, TimeUnit.SECONDS)).describedAs("worker interrupted").isTrue()
        }
    }

    /**
     * A query stalled in Postgres is cancelled there at the server cap, the caller hears DEADLINE_EXCEEDED close to the
     * cap, and the connection goes back to the pool rather than waiting on the lock.
     */
    @Test
    fun aStalledQueryIsCancelledInTheDatabaseAtTheServerCap() {
        val (_, secret) = issue("alice", "team-a")
        val cap = Duration.ofMillis(300)
        InProcessGrpc(GrpcServices(listOf(KeyGrpcService(resolving, calls(cap))), grpc.auth)).use { s ->
            withApiKeysLocked { lock ->
                val baseline = activeConnections()
                val started = System.nanoTime()
                val status = statusOf {
                    runBlocking {
                        KeyServiceCoroutineStub(s.channel)
                            .resolveKey(resolveKeyRequest { this.secret = secret }, signedIn("alice"))
                    }
                }
                val elapsed = Duration.ofNanos(System.nanoTime() - started)
                assertCode(status, Status.Code.DEADLINE_EXCEEDED)
                // The database's cancel, not the coroutine's grace timer, ended the call.
                assertThat(status.description).contains("cancelled the database statement")
                assertThat(elapsed).isLessThan(cap.plus(DomainCalls.GRACE))
                assertThat(awaitConnectionsBackTo(baseline)).describedAs("active connections").isEqualTo(baseline)
                assertThat(stalledResolves(lock)).describedAs("resolve queries still running").isZero()
            }
        }
    }

    /** A client deadline shorter than the cap bounds the statement too, not only the client's wait. */
    @Test
    fun aClientDeadlineBoundsAStalledQueryInTheDatabase() {
        val (_, secret) = issue("alice", "team-a")
        withApiKeysLocked { lock ->
            val baseline = activeConnections()
            val status = statusOf {
                runBlocking {
                    stub.withDeadlineAfter(300, TimeUnit.MILLISECONDS)
                        .resolveKey(resolveKeyRequest { this.secret = secret }, signedIn("alice"))
                }
            }
            assertCode(status, Status.Code.DEADLINE_EXCEEDED)
            assertThat(awaitConnectionsBackTo(baseline)).describedAs("active connections").isEqualTo(baseline)
            assertThat(stalledResolves(lock)).describedAs("resolve queries still running").isZero()
        }
    }

    /** The Netty port the Spring context starts answers too, so the lifecycle bean is not only wired but listening. */
    @Test
    fun theSpringStartedPortServesTheSameAnswer() {
        val (id, secret) = issue("alice", "team-a")
        val channel = releaseChannel("127.0.0.1:${lifecycle.port}", TestPki.caFile, TestPki.SERVER_NAME)
        try {
            val resolved = runBlocking {
                KeyServiceCoroutineStub(channel).withDeadlineAfter(10, TimeUnit.SECONDS)
                    .resolveKey(resolveKeyRequest { this.secret = secret }, signedIn("alice"))
            }
            assertThat(resolved.keyId).isEqualTo(id)
        } finally {
            channel.shutdownNow()
        }
    }

    /** A resolve port that blocks until it is interrupted, standing in for a database that stalls. */
    private class SlowKeys : ResolveKeyUseCase {
        val interrupted = CountDownLatch(1)

        override fun resolve(caller: Caller?, secret: String?): ApiKey {
            try {
                Thread.sleep(60_000)
            } catch (e: InterruptedException) {
                interrupted.countDown()
                throw e
            }
            error("the sleep was never interrupted")
        }
    }

    companion object {
        val ROOT = Caller("root", null, Role.ADMIN, null)
    }
}
