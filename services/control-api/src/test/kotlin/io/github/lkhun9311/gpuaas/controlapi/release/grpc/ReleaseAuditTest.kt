package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import com.sun.net.httpserver.HttpServer
import io.fabric8.kubernetes.client.ConfigBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientBuilder
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.grpc.ClusterCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcProperties
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServerLifecycle
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.assertCode
import io.github.lkhun9311.gpuaas.controlapi.grpc.signedIn
import io.github.lkhun9311.gpuaas.controlapi.grpc.statusOf
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.createReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rollbackReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import io.github.lkhun9311.gpuaas.controlapi.release.DeploymentState
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.ModelReleaseService
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseAttempt
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseOperation
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesInferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.security.TestAccess
import io.github.lkhun9311.gpuaas.controlapi.security.TestIssuer
import io.grpc.Status
import io.grpc.netty.shaded.io.grpc.netty.NettyChannelBuilder
import java.net.InetSocketAddress
import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.time.Duration
import java.util.Optional
import java.util.UUID
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import javax.sql.DataSource
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.jdbc.core.simple.JdbcClient

/** One row of the audit log as the tests read it. */
data class AuditRow(val actor: String, val role: String, val action: String, val tenant: String?, val target: String, val detail: JsonNode) {
    fun text(field: String): String? = detail.path(field).takeUnless { it.isMissingNode || it.isNull }?.asText()
}

/** The release rows of one deployment name; the log is append-only and shared, so each test names its own. */
fun JdbcClient.releaseRows(name: String): List<AuditRow> = sql(
    """
    SELECT actor, actor_role, action, tenant_id, target_id, detail::text FROM audit_log
    WHERE action LIKE 'release.%' AND target_id LIKE ? ORDER BY id
    """,
).param("%/$name%").query { rs, _ ->
    AuditRow(rs.getString(1), rs.getString(2), rs.getString(3), rs.getString(4), rs.getString(5), ObjectMapper().readTree(rs.getString(6)))
}.list()

/**
 * What the audit log holds after a release or rollback call has been answered, refusals included.
 *
 * Mutations that turn this red: skip the outcome in ModelReleaseGrpcService.recorded; skip the intent in
 * ModelReleaseService.write.
 */
@EnableKubernetesMockClient(crud = true, https = false)
class ReleaseAuditTest : PostgresTest() {

    @Autowired lateinit var production: GrpcServices

    @Autowired lateinit var journal: ReleaseJournal

    @Autowired lateinit var jdbc: JdbcClient

    @Autowired lateinit var dataSource: DataSource

    lateinit var client: KubernetesClient

    private lateinit var cluster: ReleaseCluster
    private lateinit var server: InProcessGrpc
    private lateinit var stub: ModelReleaseServiceCoroutineStub
    private val name = "a-" + UUID.randomUUID().toString().take(8)

    @BeforeEach
    fun start() {
        cluster = ReleaseCluster(client)
        cluster.tenant()
        cluster.deployment(name)
        serve(KubernetesInferenceDeployments(client), journal)
    }

    private fun serve(
        deployments: InferenceDeployments,
        journal: ReleaseJournal,
        cap: Duration = Duration.ofSeconds(5),
        namespaces: TenantNamespaces = KubernetesTenantNamespaces(client),
    ) {
        if (::server.isInitialized) {
            server.close()
        }
        val releases = ModelReleaseService(deployments, namespaces, journal, TestAccess.byRole())
        val service = ModelReleaseGrpcService(releases, EveryReplicaServes, journal, ClusterCalls(cap), Duration.ofSeconds(20), Duration.ofMillis(20), Duration.ofMillis(20))
        server = InProcessGrpc(GrpcServices(listOf(service), production.auth))
        stub = ModelReleaseServiceCoroutineStub(server.channel)
    }

    @AfterEach
    fun stop() = server.close()

    private fun create(
        id: String,
        user: String = "alice",
        uid: String = "",
        generation: Long = 0,
        operation: String = "",
        on: String = name,
    ): Release = runBlocking {
        stub.createRelease(
            createReleaseRequest {
                deployment = deploymentRef {
                    namespace = "serving-a"
                    this.name = on
                }
                release = releaseSpec {
                    releaseId = id
                    storageUri = "stub://chat/$id"
                }
                expectedUid = uid
                expectedGeneration = generation
                operationId = operation
            },
            signedIn(user),
        )
    }

    private fun rollback(user: String = "alice"): Release = runBlocking {
        stub.rollbackRelease(
            rollbackReleaseRequest {
                deployment = deploymentRef {
                    namespace = "serving-a"
                    this.name = this@ReleaseAuditTest.name
                }
            },
            signedIn(user),
        )
    }

    private fun outcomes(of: String = name) = jdbc.releaseRows(of).filter { it.action == "release.outcome" }

    @Test
    fun eachWriteLeavesItsIntentAndOneCompletedRecord() {
        val uid = cluster.uid(name)
        val gen = cluster.generation(name)
        create("r2", uid = uid, generation = gen, operation = "op-1")
        rollback()

        val rows = jdbc.releaseRows(name)
        assertThat(rows.map { it.action })
            .containsExactly("release.intent", "release.outcome", "release.intent", "release.outcome")
        val (released, back) = outcomes()
        assertThat(released.actor).isEqualTo(TestIssuer.name("alice"))
        assertThat(released.role).isEqualTo("TENANT_ADMIN")
        assertThat(released.tenant).isEqualTo("team-a")
        assertThat(released.target).isEqualTo("serving-a/$name")
        assertThat(released.text("kind")).isEqualTo("CREATE")
        assertThat(released.text("uid")).isEqualTo(uid)
        assertThat(released.text("operationId")).isEqualTo("op-1")
        assertThat(released.text("expectedGeneration")).isEqualTo("$gen")
        assertThat(released.text("code")).isEqualTo("OK")
        assertThat(released.text("effect")).isEqualTo("APPLIED")
        assertThat(released.detail["from"]["storageUri"].asText()).isEqualTo("stub://chat/r1")
        assertThat(released.detail["from"]["generation"].asLong()).isEqualTo(gen)
        assertThat(released.detail["to"]["releaseId"].asText()).isEqualTo("r2")
        // The image the request left out is the one that was written, not an empty string.
        assertThat(released.detail["to"]["image"].asText()).isEqualTo("engine:v1")
        assertThat(released.detail["to"]["generation"].asLong()).isEqualTo(gen + 1)
        assertThat(back.text("kind")).isEqualTo("ROLLBACK")
        assertThat(back.detail["from"]["releaseId"].asText()).isEqualTo("r2")
        assertThat(back.detail["to"]["storageUri"].asText()).isEqualTo("stub://chat/r1")
        assertThat(back.detail["to"]["generation"].asLong()).isEqualTo(gen + 2)
        // The intent and the outcome of one call name the same attempt, and two calls never do.
        assertThat(rows[0].text("attempt")).isEqualTo(rows[1].text("attempt")).isNotEqualTo(rows[3].text("attempt"))
    }

    /** Each refusal stops at another rule, from the role to the object's own state, and none has an intent. */
    @Test
    fun everyRefusedCallLeavesOneRefusalRecord() {
        val uid = cluster.uid(name)
        val refusals = listOf<Pair<Status.Code, () -> Any>>(
            Status.Code.PERMISSION_DENIED to { create("r2", user = "victor") },
            Status.Code.PERMISSION_DENIED to { rollback("bob") },
            Status.Code.INVALID_ARGUMENT to { create("r2", operation = "op-1") },
            Status.Code.ABORTED to { create("r2", uid = uid, generation = 99) },
            Status.Code.FAILED_PRECONDITION to { rollback() },
            Status.Code.ALREADY_EXISTS to { create("r1") },
        )
        for ((n, r) in refusals.withIndex()) {
            assertCode(statusOf { r.second() }, r.first)
            assertThat(outcomes()).describedAs("after refusal $n").hasSize(n + 1)
        }

        assertThat(jdbc.releaseRows(name).map { it.action }).containsOnly("release.outcome")
        assertThat(outcomes().map { it.text("code") }).containsExactlyElementsOf(refusals.map { it.first.name })
        assertThat(outcomes().map { it.text("effect") }).containsOnly("NOT_APPLIED")
        assertThat(outcomes().map { it.actor }).containsExactlyElementsOf(
            listOf("victor", "bob", "alice", "alice", "alice", "alice").map(TestIssuer::name),
        )
        // A caller refused before the object was read learns nothing of it, and neither does its record.
        assertThat(outcomes()[1].tenant).isEqualTo("team-b")
        assertThat(outcomes()[1].text("uid")).isNull()
        assertThat(outcomes()[3].text("uid")).isEqualTo(uid)
    }

    @Test
    fun aReplayedOperationIsRecordedAsOneAndNotAsASecondRelease() {
        val uid = cluster.uid(name)
        val gen = cluster.generation(name)
        create("r2", uid = uid, generation = gen, operation = "op-1")
        create("r2", uid = uid, generation = gen, operation = "op-1")

        assertThat(jdbc.releaseRows(name).map { it.action })
            .containsExactly("release.intent", "release.outcome", "release.outcome")
        assertThat(outcomes().map { it.text("effect") }).containsExactly("APPLIED", "REPLAYED")
        assertThat(outcomes()[1].detail["to"]["generation"].asLong()).isEqualTo(gen + 1)
    }

    /** An admin has no tenant of its own, and its release still belongs in the history of the tenant it was made for. */
    @Test
    fun anAdminsReleaseIsRecordedUnderTheNamespacesTenant() {
        create("r2", user = "root")

        assertThat(outcomes().map { it.actor to it.tenant }).containsExactly(TestIssuer.name("root") to "team-a")
    }

    /** Admission pins the image, and the record of a release names what was let through and not what was asked for. */
    @Test
    fun anAppliedReleaseIsRecordedAsAdmitted() {
        val pinning = admitting { _, sent -> ModelRelease(sent.id, sent.storageUri, "engine@sha256:pinned", "") }
        serve(pinning, journal)

        create("r2")

        assertThat(jdbc.releaseRows(name).first().detail["to"]["image"].asText()).isEqualTo("engine:v1")
        assertThat(outcomes().single().detail["to"]["image"].asText()).isEqualTo("engine@sha256:pinned")
        assertThat(outcomes().single().detail["to"]["releaseId"].asText()).isEqualTo("r2")
    }

    /**
     * The release is done, and its outcome waits in the database past the client's own deadline.
     * Waiting that long for the record would tell the client that a release logged as OK had timed out.
     */
    @Test
    fun aSlowOutcomeLeavesTheClientTimeForItsAnswer() {
        val done = CountDownLatch(1)
        val records = AtomicInteger()
        val slow = object : ReleaseJournal by journal {
            override fun complete(attempt: ReleaseAttempt, code: String) {
                records.incrementAndGet()
                done.await(20, TimeUnit.SECONDS)
                journal.complete(attempt, code)
            }
        }
        serve(KubernetesInferenceDeployments(client), slow, Duration.ofSeconds(10))
        stub = stub.withDeadlineAfter(2, TimeUnit.SECONDS)

        val answer = runCatching { create("r2") }

        assertThat(answer.exceptionOrNull()).isNull()
        assertThat(outcomes()).isEmpty()
        done.countDown()
        awaitOutcome()
        assertThat(outcomes().map { "${it.text("code")} ${it.text("effect")}" }).containsExactly("OK APPLIED")
        assertThat(records.get()).isEqualTo(1)
    }

    /**
     * A refusal is answered while its record still waits, and the server is told to stop.
     * A refused call has no intent, so nothing could complete the record after the process, and its database, are gone.
     */
    @Test
    fun aRecordStillWaitingIsWrittenBeforeTheServerStops() {
        val slow = object : ReleaseJournal by journal {
            override fun complete(attempt: ReleaseAttempt, code: String) {
                Thread.sleep(2_500)
                journal.complete(attempt, code)
            }
        }
        val service = ModelReleaseGrpcService(
            ModelReleaseService(KubernetesInferenceDeployments(client), KubernetesTenantNamespaces(client), journal, TestAccess.byRole()), EveryReplicaServes,
            slow, ClusterCalls(Duration.ofSeconds(10)), Duration.ofSeconds(20), Duration.ofMillis(20), Duration.ofMillis(20),
        )
        val lifecycle = GrpcServerLifecycle(GrpcServices(listOf(service), production.auth), GrpcProperties(port = 0, plaintext = true))
        lifecycle.start()
        val channel = NettyChannelBuilder.forAddress("127.0.0.1", lifecycle.port).usePlaintext().build()
        try {
            stub = ModelReleaseServiceCoroutineStub(channel)
            assertCode(statusOf { create("r2", user = "victor") }, Status.Code.PERMISSION_DENIED)
            assertThat(outcomes()).isEmpty()
        } finally {
            channel.shutdownNow()
            lifecycle.stop()
        }

        assertThat(outcomes().map { it.text("code") }).containsExactly("PERMISSION_DENIED")
    }

    /** With a journal that answers, the record is there when the caller is, however little time the call had. */
    @Test
    fun aPromptOutcomeIsRecordedBeforeTheAnswer() {
        val prompt = object : ReleaseJournal by journal {
            override fun complete(attempt: ReleaseAttempt, code: String) {
                Thread.sleep(100)
                journal.complete(attempt, code)
            }
        }
        serve(KubernetesInferenceDeployments(client), prompt, Duration.ofSeconds(10))

        create("r2")

        assertThat(outcomes().map { it.text("code") }).containsExactly("OK")
    }

    /** Admission put the spec back, so what stands is the release from before, and the record names that one. */
    @Test
    fun aReleaseThatChangedNothingIsRecordedAsWhatStillServes() {
        create("r2")
        cluster.ready(name)
        val gen = cluster.generation(name)
        serve(admitting { read, sent -> read.spec.named(sent.id) }, journal)

        assertThat(create("r3").current.releaseId).isEqualTo("r2")

        val outcome = outcomes().last()
        assertThat(jdbc.releaseRows(name).last { it.action == "release.intent" }.detail["to"]["releaseId"].asText()).isEqualTo("r3")
        assertThat(outcome.detail["to"]["releaseId"].asText()).isEqualTo("r2")
        assertThat(outcome.detail["to"]["storageUri"].asText()).isEqualTo("stub://chat/r2")
        assertThat(outcome.detail["to"]["generation"].asLong()).isEqualTo(gen)
    }

    /** Sends what admission makes of a release, because the mock apiserver runs no webhook. */
    private fun admitting(mutate: (DeploymentState, ModelRelease) -> ModelRelease): InferenceDeployments {
        val real = KubernetesInferenceDeployments(client)
        return object : InferenceDeployments by real {
            override fun write(
                read: DeploymentState,
                current: ModelRelease,
                previous: ModelRelease?,
                operation: ReleaseOperation.Key?,
                attempt: String,
                beforeUpdate: Runnable,
            ): DeploymentState = real.write(read, mutate(read, current), previous, operation, attempt, beforeUpdate)
        }
    }

    /**
     * The outcome waits behind something in the database for longer than the call may last.
     * The release is done, so its caller gets the answer inside the call's limit, and the record follows.
     */
    @Test
    fun aSlowOutcomeDoesNotHoldTheAnswerPastTheCallsLimit() {
        val done = CountDownLatch(1)
        val slow = object : ReleaseJournal by journal {
            override fun complete(attempt: ReleaseAttempt, code: String) {
                done.await(20, TimeUnit.SECONDS)
                journal.complete(attempt, code)
            }
        }
        serve(KubernetesInferenceDeployments(client), slow, Duration.ofSeconds(2))
        val started = System.nanoTime()

        create("r2")

        assertThat(Duration.ofNanos(System.nanoTime() - started)).isLessThan(Duration.ofSeconds(6))
        assertThat(outcomes()).isEmpty()
        done.countDown()
        awaitOutcome()
        assertThat(outcomes().map { it.text("code") }).containsExactly("OK")
    }

    /**
     * The apiserver answers the update with a refusal this API has no name for, such as a right it was not given or a
     * webhook that denies it.
     * The caller gets the same INTERNAL as before, and the log knows that nothing was written.
     */
    @Test
    fun anUpdateTheApiserverRefusedIsRecordedAsNotApplied() {
        val upstream = client.configuration.masterUrl.trimEnd('/')
        val http = HttpClient.newHttpClient()
        val proxy = HttpServer.create(InetSocketAddress("127.0.0.1", 0), 0)
        proxy.createContext("/") { x ->
            val refusal = """{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403,"message":"no"}"""
            val (code, body) = if (x.requestMethod == "PUT") {
                403 to refusal.toByteArray()
            } else {
                val answer = http.send(HttpRequest.newBuilder(URI(upstream + x.requestURI)).build(), HttpResponse.BodyHandlers.ofByteArray())
                answer.statusCode() to answer.body()
            }
            x.responseHeaders.add("Content-Type", "application/json")
            x.sendResponseHeaders(code, body.size.toLong())
            x.responseBody.use { it.write(body) }
        }
        proxy.start()
        val config = ConfigBuilder(client.configuration).withMasterUrl("http://127.0.0.1:${proxy.address.port}").build()
        try {
            KubernetesClientBuilder().withConfig(config).build().use { behind ->
                serve(KubernetesInferenceDeployments(behind), journal)
                assertCode(statusOf { create("r2") }, Status.Code.INTERNAL)
            }
        } finally {
            proxy.stop(0)
        }

        assertThat(jdbc.releaseRows(name).map { it.action }).containsExactly("release.intent", "release.outcome")
        assertThat(outcomes().single().text("effect")).isEqualTo("NOT_APPLIED")
        assertThat(outcomes().single().text("code")).isEqualTo("INTERNAL")
        assertThat(cluster.serves(name)).isEqualTo("stub://chat/r1")
    }

    /**
     * The intent waits for a lock in the database, and the call has a second to live.
     * The driver does not give up its socket for an interrupt, so the statement itself must end with the call; otherwise
     * the caller waits past the limit the server promises.
     */
    @Test
    fun aStalledIntentEndsWithTheCall() {
        serve(KubernetesInferenceDeployments(client), journal, Duration.ofSeconds(1))
        dataSource.connection.use { blocker ->
            blocker.autoCommit = false
            blocker.createStatement().use { it.execute("LOCK TABLE audit_log IN SHARE ROW EXCLUSIVE MODE") }
            val started = System.nanoTime()

            assertCode(statusOf { create("r2") }, Status.Code.DEADLINE_EXCEEDED)

            assertThat(Duration.ofNanos(System.nanoTime() - started)).isLessThan(Duration.ofMillis(2_500))
            blocker.rollback()
        }
        assertThat(cluster.serves(name)).isEqualTo("stub://chat/r1")
        awaitOutcome()
        assertThat(jdbc.releaseRows(name).map { "${it.action} ${it.text("effect")} ${it.text("code")}" })
            .containsExactly("release.outcome NOT_APPLIED DEADLINE_EXCEEDED")
    }

    private fun awaitOutcome() {
        val until = System.nanoTime() + Duration.ofSeconds(10).toNanos()
        while (outcomes().isEmpty() && System.nanoTime() < until) {
            Thread.sleep(50)
        }
    }

    /**
     * The namespace passes to another tenant while an admin's call runs, and an admin may act for either.
     * The record names the tenant the call began under, so a write made for the new one would be missing from its
     * history and stand in the other's.
     * Handed over before the object is read, the record does not hold anything of an object that is the new tenant's.
     */
    @Test
    fun anAdminsWriteIsAbortedWhenTheNamespaceChangesOwner() {
        create("r2")
        cluster.ready(name)
        val before = cluster.get(name).metadata.resourceVersion
        for (rollback in listOf(false, true)) {
            for (handedOverAfter in listOf(1, 2)) {
                val case = "${if (rollback) "rollback" else "create"}, handed over after read $handedOverAfter"
                val rows = jdbc.releaseRows(name).size
                val live = KubernetesTenantNamespaces(client)
                val reads = AtomicInteger()
                val changing = object : TenantNamespaces by live {
                    override fun namespace(namespace: String): Optional<TenantNamespaces.Namespace> =
                        if (reads.incrementAndGet() > handedOverAfter) {
                            Optional.of(TenantNamespaces.Namespace("team-b", false))
                        } else {
                            live.namespace(namespace)
                        }
                }
                serve(KubernetesInferenceDeployments(client), journal, namespaces = changing)

                val refused = statusOf { if (rollback) rollback("root") else create("r3", user = "root") }

                assertThat(cluster.get(name).metadata.resourceVersion).describedAs("$case: written").isEqualTo(before)
                assertCode(refused, Status.Code.ABORTED)
                assertThat(refused.description).describedAs(case).contains("owner").contains("nothing was written")
                val added = jdbc.releaseRows(name).drop(rows)
                assertThat(added.map { it.action }).describedAs(case)
                    .containsExactlyElementsOf(if (handedOverAfter == 1) listOf("release.outcome") else listOf("release.intent", "release.outcome"))
                assertThat(added.last().text("effect")).describedAs(case).isEqualTo("NOT_APPLIED")
                assertThat(added.last().text("code")).describedAs(case).isEqualTo("ABORTED")
                assertThat(added.map { it.tenant }).describedAs(case).containsOnly("team-a")
                assertThat(added.last().text("uid") == null).describedAs("$case: object read").isEqualTo(handedOverAfter == 1)
            }
        }
    }

    /**
     * A conflict is followed by another look at the object, for the same operation done by somebody else.
     * A namespace that changed its owner is no conflict, and what that look would find, here a cluster that does not
     * answer, must not take the place of the reason.
     */
    @Test
    fun aChangedOwnerEndsAnOperationWithoutAnotherLook() {
        val live = KubernetesTenantNamespaces(client)
        val reads = AtomicInteger()
        val changing = object : TenantNamespaces by live {
            override fun namespace(namespace: String): Optional<TenantNamespaces.Namespace> = when (reads.incrementAndGet()) {
                1, 2 -> live.namespace(namespace)
                3 -> Optional.of(TenantNamespaces.Namespace("team-b", false))
                else -> throw ClusterUnavailableException("the Kubernetes API is unavailable", null)
            }
        }
        serve(KubernetesInferenceDeployments(client), journal, namespaces = changing)

        val refused = statusOf {
            create("r2", user = "root", uid = cluster.uid(name), generation = cluster.generation(name), operation = "op-1")
        }

        assertCode(refused, Status.Code.ABORTED)
        assertThat(refused.description).contains("owner")
        assertThat(reads.get()).isEqualTo(3)
        assertThat(outcomes().map { "${it.text("effect")} ${it.text("code")}" }).containsExactly("NOT_APPLIED ABORTED")
    }

    /** A refused call chooses its own strings, so it can neither escape its record nor fill the log with one. */
    @Test
    fun aRefusedCallsStringsAreStoredBoundedAndWithoutNul() {
        val pair = "😀"
        assertCode(statusOf { create("r2", on = "$name\u0000x") }, Status.Code.INVALID_ARGUMENT)
        assertCode(statusOf { create("x" + pair.repeat(100_000), user = "victor") }, Status.Code.PERMISSION_DENIED)

        val rows = outcomes()
        assertThat(rows.map { it.text("code") }).containsExactly("INVALID_ARGUMENT", "PERMISSION_DENIED")
        assertThat(rows[0].text("name")).isEqualTo("$name�x")
        assertThat(rows[1].detail["to"]["releaseId"].asText()).hasSizeLessThan(1100).endsWith("(200001 characters)")
    }
}
