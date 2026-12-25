package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import com.fasterxml.jackson.databind.ObjectMapper
import com.fasterxml.jackson.databind.node.ObjectNode
import com.sun.net.httpserver.HttpServer
import io.fabric8.kubernetes.client.Config
import io.fabric8.kubernetes.client.ConfigBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientBuilder
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.fabric8.kubernetes.client.server.mock.KubernetesMockServer
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.grpc.ClusterCalls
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
import io.github.lkhun9311.gpuaas.controlapi.release.ConcurrentReleaseException
import io.github.lkhun9311.gpuaas.controlapi.release.DeploymentState
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.ModelReleaseService
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseAttempt
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseDeniedException
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseIntent
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseResult
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseUnchangedException
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.GPU_QUOTA_POLICIES
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesInferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.OPERATIONS_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.PREVIOUS_RELEASE_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.RELEASE_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.security.TestAccess
import io.grpc.Status
import io.grpc.StatusException
import java.net.InetSocketAddress
import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.time.Duration
import java.util.Optional
import java.util.concurrent.CyclicBarrier
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicReference
import kotlin.random.Random
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired

private val MAPPER = ObjectMapper()

private const val PINNED = "engine@sha256:0a51ea5b"

/** What the history leaves free of it, for annotations that admission adds after the history was measured. */
private const val HEADROOM = 16 * 1024

/** The apiserver's own limit on one object's annotations. */
private const val ANNOTATION_LIMIT = 256 * 1024

/**
 * The caller's intent across calls: the release a write was decided on, and the operation ID that ties a retry to its
 * first attempt.
 *
 * Mutations that turn this red: skip the expected-release check in ModelReleaseService.create or rollback; skip the
 * lookup of the operation before the write, or after a conflict; leave the operation out of the object's update.
 */
@EnableKubernetesMockClient(crud = true, https = false)
class ReleaseIntentTest : PostgresTest() {

    @Autowired lateinit var production: GrpcServices

    @Autowired lateinit var journal: ReleaseJournal

    lateinit var client: KubernetesClient

    lateinit var mockServer: KubernetesMockServer

    private lateinit var cluster: ReleaseCluster
    private val replicas = ArrayList<AutoCloseable>()
    private lateinit var stub: ModelReleaseServiceCoroutineStub

    @BeforeEach
    fun start() {
        cluster = ReleaseCluster(client)
        cluster.tenant()
        cluster.deployment()
        stub = replica()
    }

    @AfterEach
    fun stop() = replicas.forEach { it.close() }

    /** One control API process: nothing is shared with another but the apiserver. */
    private fun replica(
        config: Config = client.configuration,
        wrap: (InferenceDeployments) -> InferenceDeployments = { it },
    ): ModelReleaseServiceCoroutineStub {
        val own = KubernetesClientBuilder().withConfig(config).build()
        val releases = ModelReleaseService(wrap(KubernetesInferenceDeployments(own)), KubernetesTenantNamespaces(own), journal, TestAccess.byRole())
        val service = ModelReleaseGrpcService(
            releases, EveryReplicaServes, journal, ClusterCalls(Duration.ofSeconds(10)), Duration.ofSeconds(20), Duration.ofMillis(20), Duration.ofMillis(20),
        )
        val server = InProcessGrpc(GrpcServices(listOf(service), production.auth))
        replicas += server
        replicas += own
        return ModelReleaseServiceCoroutineStub(server.channel)
    }

    private suspend fun ModelReleaseServiceCoroutineStub.send(
        id: String,
        uid: String,
        generation: Long,
        operation: String,
        user: String = "alice",
        name: String = "chat",
    ): Release = createRelease(
        createReleaseRequest {
            deployment = deploymentRef {
                namespace = "serving-a"
                this.name = name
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

    private fun create(
        id: String,
        uid: String = "",
        generation: Long = 0,
        operation: String = "",
        user: String = "alice",
        on: ModelReleaseServiceCoroutineStub = stub,
    ): Release = runBlocking { on.send(id, uid, generation, operation, user) }

    private fun rollback(
        uid: String = "",
        generation: Long = 0,
        operation: String = "",
        on: ModelReleaseServiceCoroutineStub = stub,
    ): Release = runBlocking {
        on.rollbackRelease(
            rollbackReleaseRequest {
                deployment = deploymentRef {
                    namespace = "serving-a"
                    name = "chat"
                }
                this.uid = uid
                this.generation = generation
                operationId = operation
            },
            signedIn("alice"),
        )
    }

    // --- the expected release --------------------------------------------------------------------------------------

    /** Two callers decide on r1; the one that arrives second would otherwise replace a release it never saw. */
    @Test
    fun aDelayedReleaseAfterANewerOneIsAborted() {
        val uid = cluster.uid()
        val decidedOn = cluster.generation()
        create("r2")
        cluster.ready()

        assertCode(statusOf { create("late", uid, decidedOn) }, Status.Code.ABORTED)
        assertThat(cluster.serves()).isEqualTo("stub://chat/r2")
    }

    @Test
    fun aDelayedRollbackAfterANewerReleaseIsAborted() {
        val r2 = create("r2")
        cluster.ready()
        create("r3")
        cluster.ready()

        assertCode(statusOf { rollback(r2.uid, r2.generation) }, Status.Code.ABORTED)
        assertCode(statusOf { rollback(r2.uid, r2.generation, "op-late") }, Status.Code.ABORTED)
        assertThat(cluster.serves()).isEqualTo("stub://chat/r3")
    }

    /** Generations restart on a new object, so the generation alone would match a successor. */
    @Test
    fun aReleaseDecidedOnADeletedDeploymentIsAbortedOnItsSuccessor() {
        val uid = cluster.uid()
        val decidedOn = cluster.generation()
        cluster.delete()
        cluster.deployment()
        assertThat(cluster.generation()).isEqualTo(decidedOn)

        assertCode(statusOf { create("r2", uid, decidedOn) }, Status.Code.ABORTED)
        assertThat(cluster.serves()).isEqualTo("stub://chat/r1")
    }

    @Test
    fun aReleaseOnTheExpectedReleaseIsWritten() {
        assertThat(create("r2", cluster.uid(), cluster.generation()).current.storageUri).isEqualTo("stub://chat/r2")
        assertThat(cluster.serves()).isEqualTo("stub://chat/r2")
    }

    /** Half a precondition, or an operation ID without one, reads as a check that is not made, so neither is accepted. */
    @Test
    fun anIncompleteIntentIsInvalid() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        assertCode(statusOf { create("r2", uid = uid) }, Status.Code.INVALID_ARGUMENT)
        assertCode(statusOf { create("r2", generation = gen) }, Status.Code.INVALID_ARGUMENT)
        assertCode(statusOf { create("r2", uid, -1) }, Status.Code.INVALID_ARGUMENT)
        assertCode(statusOf { create("r2", operation = "op-1") }, Status.Code.INVALID_ARGUMENT)
        assertCode(statusOf { rollback(uid = uid, operation = "op-1") }, Status.Code.INVALID_ARGUMENT)
        for (bad in listOf("has space", "a/b", "x".repeat(129), "line\nbreak")) {
            assertCode(statusOf { create("r2", uid, gen, bad) }, Status.Code.INVALID_ARGUMENT)
        }
        assertThat(cluster.serves()).isEqualTo("stub://chat/r1")
    }

    // --- the operation ID ------------------------------------------------------------------------------------------

    /** The process that wrote the release is gone; the retry reaches one that never saw the first attempt. */
    @Test
    fun aRetryAfterARestartWritesOnceAndReturnsTheFirstResult() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        val first = create("r2", uid, gen, "op-1")
        val version = cluster.get().metadata.resourceVersion
        stop()
        replicas.clear()

        val again = runCatching { create("r2", uid, gen, "op-1", on = replica()) }

        assertThat(again.exceptionOrNull()).isNull()
        assertThat(again.getOrThrow()).isEqualTo(first)
        assertThat(first.operationId).isEqualTo("op-1")
        assertThat(first.previous.storageUri).isEqualTo("stub://chat/r1")
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)
    }

    /** The first result is what happened, so a later release does not change the answer and is not undone by asking. */
    @Test
    fun aRetryAfterANewerReleaseReturnsTheFirstResultAndLeavesTheNewerOne() {
        val first = create("r2", cluster.uid(), cluster.generation(), "op-1")
        cluster.ready()
        create("r3")
        cluster.ready()

        assertThat(create("r2", first.uid, first.generation - 1, "op-1")).isEqualTo(first)
        assertThat(cluster.serves()).isEqualTo("stub://chat/r3")
    }

    @Test
    fun aRetriedRollbackWritesOnceAndReturnsTheFirstResult() {
        val r2 = create("r2")
        val first = rollback(r2.uid, r2.generation, "op-back")
        val version = cluster.get().metadata.resourceVersion

        val again = runCatching { rollback(r2.uid, r2.generation, "op-back") }

        assertThat(again.exceptionOrNull()).isNull()
        assertThat(again.getOrThrow()).isEqualTo(first)
        assertThat(first.current.storageUri).isEqualTo("stub://chat/r1")
        assertThat(first.operationId).isEqualTo("op-back")
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)
    }

    @Test
    fun theSameOperationIdWithADifferentRequestIsRefused() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        val first = create("r2", uid, gen, "op-1")
        cluster.ready()

        assertCode(statusOf { create("other", uid, gen, "op-1") }, Status.Code.INVALID_ARGUMENT)
        assertCode(statusOf { create("other", first.uid, first.generation, "op-1") }, Status.Code.INVALID_ARGUMENT)
        // The same fields with a newer expected release are a new decision, so they are another request too.
        assertCode(statusOf { create("r2", first.uid, first.generation, "op-1") }, Status.Code.INVALID_ARGUMENT)
        assertCode(statusOf { rollback(first.uid, first.generation, "op-1") }, Status.Code.INVALID_ARGUMENT)
        // Another caller's request is not this one, even when every field is equal.
        assertCode(statusOf { create("r2", uid, gen, "op-1", user = "root") }, Status.Code.INVALID_ARGUMENT)
        assertThat(cluster.serves()).isEqualTo("stub://chat/r2")
    }

    /**
     * Two replicas get the same request and both read the object before either writes.
     * The apiserver accepts one update, and the caller of the other must still get the first result.
     */
    @Test
    fun theSameOperationOnTwoReplicasAtOnceWritesOnce() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        val both = CyclicBarrier(2)
        val reads = AtomicInteger()
        val together = { real: InferenceDeployments ->
            object : InferenceDeployments by real {
                override fun find(namespace: String, name: String): Optional<DeploymentState> {
                    val state = real.find(namespace, name)
                    // Only each replica's first read waits; the one after a conflict has no partner.
                    if (reads.incrementAndGet() <= 2) {
                        both.await(10, TimeUnit.SECONDS)
                    }
                    return state
                }
            }
        }
        val stubs = listOf(replica(wrap = together), replica(wrap = together))

        val results = runBlocking(Dispatchers.IO) {
            stubs.map { s -> async { runCatching { s.send("r2", uid, gen, "op-1") } } }.awaitAll()
        }

        assertThat(results.map { it.exceptionOrNull() }).containsOnlyNulls()
        assertThat(results[0].getOrThrow()).isEqualTo(results[1].getOrThrow())
        assertThat(cluster.generation()).isEqualTo(gen + 1)
        assertThat(cluster.serves()).isEqualTo("stub://chat/r2")
    }

    /**
     * Only the last operations are remembered, so an ID can be forgotten while its caller still retries.
     * The retry is then stale by its own precondition, which is why an operation ID requires one.
     */
    @Test
    fun aRetryWhoseIdWasForgottenIsAbortedAndNotAppliedAgain() {
        val uid = cluster.uid()
        val start = cluster.generation()
        val first = create("m0", uid, start, "op-0")
        cluster.ready()
        for (i in 1..15) {
            create("m$i", uid, cluster.generation(), "op-$i")
            cluster.ready()
        }
        // Sixteen operations are held, the first of them included.
        assertThat(create("m0", uid, start, "op-0")).isEqualTo(first)

        create("m16", uid, cluster.generation(), "op-16")
        cluster.ready()

        val refused = statusOf { create("m0", uid, start, "op-0") }
        assertCode(refused, Status.Code.ABORTED)
        // It was written once, so the caller must not read this as a release that never happened.
        assertThat(refused.description).contains("op-0").contains("outcome is unknown")
        assertThat(cluster.serves()).isEqualTo("stub://chat/m16")
    }

    /**
     * A restore can put the old object's operations beside a record its successor wrote for itself, and only the UID the
     * caller expects then says that the operation never ran here.
     */
    @Test
    fun anOperationRestoredOntoASuccessorIsAborted() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        create("r2", uid, gen, "op-1")
        val operations = cluster.get().metadata.annotations[OPERATIONS_ANNOTATION]!!
        cluster.delete()
        cluster.deployment()
        // The successor was released to the same model on its own, so its spec does not give the copy away.
        create("r2")
        cluster.ready()
        val version = cluster.get().metadata.resourceVersion
        cluster.edit { it.metadata.annotations[OPERATIONS_ANNOTATION] = operations }
        assertThat(cluster.get().metadata.resourceVersion).isNotEqualTo(version)

        assertCode(statusOf { create("r2", uid, gen, "op-1") }, Status.Code.ABORTED)
        assertThat(cluster.generation()).isEqualTo(gen + 1)
    }

    // --- what admission makes of the update ----------------------------------------------------------------------------

    /**
     * Admission resolves the requested tag to the digest already in the spec, so the update stores the annotations and
     * no spec change, and the apiserver leaves the generation where it was.
     * Both answers must name that generation, because a rollout stream of the next one would wait for a release that was
     * never made, or follow somebody else's.
     */
    @Test
    fun aReleaseAdmissionTurnedIntoNoChangeAnswersTheGenerationThatStands() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v2"))

        val first = pinning.sendImage("engine:v2", uid, gen, "op-1")

        assertThat(cluster.generation()).isEqualTo(gen)
        assertThat(first.generation).isEqualTo(gen)
        assertThat(first.operationId).isEqualTo("op-1")
        val version = cluster.get().metadata.resourceVersion
        // The controller writes its status meanwhile, which moves the object's version and not its generation.
        @Suppress("UNCHECKED_CAST")
        cluster.edit { (it.additionalProperties["status"] as MutableMap<String, Any?>)["readyReplicas"] = 2 }
        val afterStatus = cluster.get().metadata.resourceVersion
        assertThat(afterStatus).isNotEqualTo(version)

        val again = runCatching { pinning.sendImage("engine:v2", uid, gen, "op-1") }

        assertThat(again.exceptionOrNull()).isNull()
        assertThat(again.getOrThrow()).isEqualTo(first)
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(afterStatus)
    }

    /** The generation this release would have made was made by an edit, so nothing may present it as the release's. */
    @Test
    fun aReleaseThatChangedNothingIsNotCreditedWithALaterEditsGeneration() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v2"))
        // It has no name, so what stands later under no name is not told apart from it by that.
        pinning.sendImage("engine:v2", uid, gen, "op-1", id = "")
        cluster.editSpec { it["image"] = "engine:edited" }
        assertThat(cluster.generation()).isEqualTo(gen + 1)

        assertCode(statusOf { pinning.sendImage("engine:v2", uid, gen, "op-1", id = "") }, Status.Code.ABORTED)
        assertThat(cluster.generation()).isEqualTo(gen + 1)

        // Exactly what was sent, two generations on: the one this release could have made held something else.
        cluster.editSpec { it["image"] = "engine:v2" }
        assertCode(statusOf { pinning.sendImage("engine:v2", uid, gen, "op-1", id = "") }, Status.Code.ABORTED)
        assertThat(cluster.generation()).isEqualTo(gen + 2)
    }

    /**
     * Admission turned an image-only release into no change, and one later edit sets that image and another model.
     * The image alone matches what was sent, and the generation holds a release nobody asked this API for.
     */
    @Test
    fun aRetryDoesNotReportAnEditThatOnlyContainsWhatWasSent() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v2"))
        assertThat(pinning.sendImage("engine:v2", uid, gen, "op-1").generation).isEqualTo(gen)
        cluster.editSpec {
            it["image"] = "engine:v2"
            @Suppress("UNCHECKED_CAST")
            (it["model"] as MutableMap<String, Any?>)["storageUri"] = "stub://chat/edited"
        }
        assertThat(cluster.generation()).isEqualTo(gen + 1)

        assertCode(statusOf { pinning.sendImage("engine:v2", uid, gen, "op-1") }, Status.Code.ABORTED)
        assertThat(cluster.serves()).isEqualTo("stub://chat/edited")
    }

    /** The same with a field no release carries: the replicas are not this operation's, so the generation is not either. */
    @Test
    fun aRetryDoesNotReportAnEditThatAlsoChangedAnotherField() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v2"))
        pinning.sendImage("engine:v2", uid, gen, "op-1")
        cluster.editSpec {
            it["image"] = "engine:v2"
            it["replicas"] = 3
        }

        assertCode(statusOf { pinning.sendImage("engine:v2", uid, gen, "op-1") }, Status.Code.ABORTED)
    }

    /**
     * Admission drops the kept rollback target and leaves the rest, so the object has nothing to roll back to.
     * An answer that named one would promise a rollback that is then refused, on the first call or on its retry.
     */
    @Test
    fun aRollbackTargetAdmissionDroppedIsNotReported() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        val dropping = admitting { it.replace("$PREVIOUS_RELEASE_ANNOTATION\"", "example.com/dropped\"") }

        val first = dropping.sendImage("", uid, gen, "op-1", storage = "stub://chat/r2")

        assertThat(first.generation).isEqualTo(gen + 1)
        assertThat(first.hasPrevious()).isFalse()
        assertThat(first.operationId).isEmpty()
        assertCode(statusOf { dropping.sendImage("", uid, gen, "op-1", storage = "stub://chat/r2") }, Status.Code.ABORTED)
    }

    /**
     * Admission turned the release into no change and dropped the kept rollback target as well.
     * The outcome is unknown while the expected generation still matches, so the precondition alone would let the retry
     * write a second time.
     */
    @Test
    fun aRetryOfAnUnknownOutcomeAtTheExpectedGenerationWritesNothing() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val both = admitting { pin("engine:v2")(it).replace("$PREVIOUS_RELEASE_ANNOTATION\"", "example.com/dropped\"") }
        val first = both.sendImage("engine:v2", uid, gen, "op-1")
        assertThat(first.generation).isEqualTo(gen)
        assertThat(first.operationId).isEmpty()
        val version = cluster.get().metadata.resourceVersion

        val refused = runCatching { both.sendImage("engine:v2", uid, gen, "op-1") }.exceptionOrNull()

        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)
        assertCode((refused as StatusException).status, Status.Code.ABORTED)
        assertThat(refused.status.description).contains("outcome is unknown")
    }

    /** What a later release finds is settled for good, so the operation keeps its generation while others follow it. */
    @Test
    fun aReleaseThatChangedNothingKeepsItsGenerationThroughLaterReleases() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v2"))
        val first = pinning.sendImage("engine:v2", uid, gen, "op-1")
        create("r3")
        cluster.ready()
        create("r4")

        assertThat(pinning.sendImage("engine:v2", uid, gen, "op-1")).isEqualTo(first)
        assertThat(cluster.serves()).isEqualTo("stub://chat/r4")
    }

    /**
     * Admission pins the image of a release that also names a new model, so the generation holds another spec than the
     * one that was sent.
     * Whether admission or a later edit made the difference cannot be told from the object, so only the first answer,
     * which the apiserver gave, is a success, and it says that a retry will not be recognised.
     */
    @Test
    fun aReleaseAdmissionRewroteInPartIsAnsweredOnceAndItsRetryIsAborted() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v1"))

        val first = pinning.sendImage("", uid, gen, "op-1", storage = "stub://chat/r2")

        assertThat(cluster.generation()).isEqualTo(gen + 1)
        assertThat(first.generation).isEqualTo(gen + 1)
        assertThat(first.current.storageUri).isEqualTo("stub://chat/r2")
        // What the generation holds, not the tag that was kept in the request.
        assertThat(first.current.image).isEqualTo(PINNED)
        assertThat(first.operationId).isEmpty()
        assertCode(statusOf { pinning.sendImage("", uid, gen, "op-1", storage = "stub://chat/r2") }, Status.Code.ABORTED)
        assertThat(cluster.generation()).isEqualTo(gen + 1)
    }

    /**
     * Admission rewrote everything the release changed, so the object holds nothing that ties its generation to it.
     * The first answer comes from the apiserver and is right; it says that a retry will not be recognised, and the
     * retry is refused and not applied again.
     */
    @Test
    fun aReleaseAdmissionRewroteEntirelyIsAnsweredOnceAndItsRetryIsAborted() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v2"))

        val first = pinning.sendImage("engine:v2", uid, gen, "op-1")

        assertThat(first.generation).isEqualTo(gen + 1).isEqualTo(cluster.generation())
        assertThat(first.current.image).isEqualTo(PINNED)
        assertThat(first.operationId).isEmpty()
        assertCode(statusOf { pinning.sendImage("engine:v2", uid, gen, "op-1") }, Status.Code.ABORTED)
        assertThat(cluster.generation()).isEqualTo(gen + 1)
    }

    /** JSON keys have no order, and the object can come back with another one than it was sent in. */
    @Test
    fun aSpecReturnedInAnotherKeyOrderIsTheSameSpec() {
        fun reversed(v: Any?): Any? = when (v) {
            is Map<*, *> -> v.entries.reversed().associate { it.key to reversed(it.value) }
            else -> v
        }
        val json = ObjectMapper()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val reordering = admitting { json.writeValueAsString(reversed(json.readValue(it, Map::class.java))) }

        val first = reordering.sendImage("engine:v2", uid, gen, "op-1", storage = "stub://chat/r2")

        assertThat(first.operationId).isEqualTo("op-1")
        assertThat(reordering.sendImage("engine:v2", uid, gen, "op-1", storage = "stub://chat/r2")).isEqualTo(first)
    }

    /**
     * The one limit of "at most once", pinned so that a change to it is noticed.
     * Admission undid the release and took the record off the same update, so the object is as it was before the call.
     * The first answer says that the operation is not remembered, and nothing else ever can.
     */
    @Test
    fun aRecordStrippedFromAReleaseThatChangedNothingLeavesNoTraceOfIt() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val stripping = admitting { pin("engine:v2")(it).replace("$OPERATIONS_ANNOTATION\"", "example.com/dropped\"") }

        val first = stripping.sendImage("engine:v2", uid, gen, "op-1")

        assertThat(first.generation).isEqualTo(gen)
        assertThat(first.operationId).isEmpty()
        assertThat(stub.sendImage("engine:v2", uid, gen, "op-1").generation).isEqualTo(gen + 1)
    }

    /** An admission policy that drops annotations it does not know takes the memory with it, and the answer says so. */
    @Test
    fun aReleaseWhoseRecordAdmissionDroppedSaysThatItIsNotRemembered() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        val dropping = admitting { it.replace("$OPERATIONS_ANNOTATION\"", "example.com/dropped\"") }

        val first = dropping.sendImage("", uid, gen, "op-1", storage = "stub://chat/r2")

        assertThat(first.generation).isEqualTo(gen + 1)
        assertThat(first.operationId).isEmpty()
        assertCode(statusOf { dropping.sendImage("", uid, gen, "op-1", storage = "stub://chat/r2") }, Status.Code.ABORTED)
    }

    /**
     * A release of a model and an image, whose model somebody replaced since: the image alone still matches, and is no
     * evidence that the release stands.
     * An edit of an unrelated field hides the outcome as well, because the object then holds a generation the release
     * cannot have made.
     * The caller is told that the outcome is unknown and where to look, and not that its release was refused.
     */
    @Test
    fun aRetryAfterAnOutsideEditIsUnknownAndLeavesTheEdit() {
        val edits = mapOf<String, (MutableMap<String, Any?>) -> Unit>(
            "model" to {
                @Suppress("UNCHECKED_CAST")
                (it["model"] as MutableMap<String, Any?>)["storageUri"] = "stub://chat/edited"
            },
            "replicas" to { it["replicas"] = 3 },
        )
        for ((name, edit) in edits) {
            cluster.deployment(name)
            val uid = cluster.uid(name)
            val gen = cluster.generation(name)
            stub.sendImage("engine:v2", uid, gen, "op-1", storage = "stub://chat/r2", name = name)
            cluster.editSpec(name, edit)

            val refused = statusOf { stub.sendImage("engine:v2", uid, gen, "op-1", storage = "stub://chat/r2", name = name) }

            assertCode(refused, Status.Code.ABORTED)
            assertThat(refused.description).contains("op-1").contains("outcome is unknown").contains("kubectl get inferencedeployment $name")
            assertThat(cluster.generation(name)).isEqualTo(gen + 2)
        }
    }

    private fun ModelReleaseServiceCoroutineStub.sendImage(
        requestedImage: String,
        uid: String,
        generation: Long,
        operation: String,
        storage: String = "stub://chat/r1",
        name: String = "chat",
        id: String = "r2",
    ): Release = runBlocking {
        createRelease(
            createReleaseRequest {
                deployment = deploymentRef {
                    namespace = "serving-a"
                    this.name = name
                }
                release = releaseSpec {
                    releaseId = id
                    storageUri = storage
                    image = requestedImage
                }
                expectedUid = uid
                expectedGeneration = generation
                operationId = operation
            },
            signedIn("alice"),
        )
    }

    /**
     * Every release, under every admission behaviour, followed by every sequence of up to two changes, and then retried.
     *
     * The oracle is the whole spec the object held at each generation, noted as it went, which no rule under test sees.
     * A retry may answer success only for the generation the write itself left, or for one that holds the whole spec
     * that was sent, field for field, and it must report the release that generation held.
     * It never writes, and every other answer says that the outcome is unknown.
     */
    @Test
    fun noRetryEverReportsAReleaseTheObjectDidNotHold() {
        val sent = mapOf(
            "model" to Content("stub://chat/r2", "engine:v1"),
            "image" to Content("stub://chat/r1", "engine:v2"),
            "both" to Content("stub://chat/r2", "engine:v2"),
        )
        val pinV2: (String) -> String = pin("engine:v2")
        val mirror: (String) -> String =
            { it.replace("\"storageUri\":\"stub://chat/r2\"", "\"storageUri\":\"stub://mirror/r2\"") }
        // The old model comes back, as a policy that allows only approved ones could make it.
        val keep: (String) -> String =
            { it.replace("\"storageUri\":\"stub://chat/r2\"", "\"storageUri\":\"stub://chat/r1\"") }
        val admissions = mapOf<String, (String) -> String>(
            "none" to { it },
            "pin" to pinV2,
            "mirror" to mirror,
            "pin and mirror" to { mirror(pinV2(it)) },
            "keep the old model" to keep,
            "pin and keep the old model" to { keep(pinV2(it)) },
        )
        val sequences = listOf(emptyList<Step>()) + Step.entries.map { listOf(it) } +
            Step.entries.flatMap { a -> Step.entries.map { listOf(a, it) } }
        val answers = HashMap<String, Int>()
        for ((admission, mutate) in admissions) {
            val admitted = KubernetesClientBuilder().withConfig(admittingConfig(mutate)).build().also { replicas += it }
            val service = ModelReleaseService(KubernetesInferenceDeployments(admitted), KubernetesTenantNamespaces(admitted), silent, TestAccess.byRole())
            for (image in listOf("engine:v1", PINNED)) {
                for ((what, content) in sent) {
                    // A release may keep the image it finds, and then only its model is a change.
                    val asked = if (what == "model") content.copy(image = image) else content
                    for (steps in sequences) {
                        val outcome = retryAfter(service, "p", image, asked, steps, "$admission, $image, $what, $steps")
                        // The mock apiserver looks through every object it holds, so thousands of them would slow it down.
                        cluster.delete("p")
                        // It also keeps every request it was sent until one is taken, which would fill the test's heap.
                        while (mockServer.takeRequest(0, TimeUnit.MILLISECONDS) != null) {
                            // Nothing here reads them.
                        }
                        answers.merge(if (steps.isEmpty()) "$outcome at once" else outcome, 1, Int::plus)
                    }
                }
            }
        }
        // Both answers must occur, or the rule could pass by never answering or the oracle by never being asked.
        assertThat(answers.keys).containsExactlyInAnyOrder("success at once", "unknown at once", "success", "unknown")
        assertThat(answers.values.sum()).isEqualTo(admissions.size * 2 * sent.size * sequences.size)
    }

    /** Thousands of calls would fill the shared audit log, and leave as many open intents for the reconciler's tests. */
    private val silent by lazy {
        object : ReleaseJournal by journal {
            override fun intend(attempt: ReleaseAttempt) = Unit
        }
    }

    private data class Content(val storageUri: String, val image: String)

    private enum class Step {
        MODEL_EDITED, IMAGE_EDITED, BOTH_EDITED, MODEL_REVERTED, IMAGE_REVERTED, BOTH_REVERTED, MODEL_AS_SENT,
        IMAGE_AS_SENT, BOTH_AS_SENT, IMAGE_AS_SENT_MODEL_EDITED, MODEL_AS_SENT_IMAGE_EDITED, BOTH_AS_SENT_AND_REPLICAS,
        REPLICAS, STATUS, LATER_RELEASE,
    }

    private fun retryAfter(
        service: ModelReleaseService,
        name: String,
        image: String,
        asked: Content,
        steps: List<Step>,
        case: String,
    ): String {
        cluster.deployment(name, image = image)
        val held = HashMap<Long, Map<String, Any?>>()
        fun note(): Pair<Long, Content> {
            val o = cluster.get(name)
            @Suppress("UNCHECKED_CAST")
            held[o.metadata.generation] = o.additionalProperties["spec"] as Map<String, Any?>
            return o.metadata.generation to Content(cluster.serves(o), cluster.image(o))
        }
        val (from, before) = note()
        @Suppress("UNCHECKED_CAST")
        val sent = held.getValue(from) + mapOf(
            "model" to held.getValue(from)["model"] as Map<String, Any?> + ("storageUri" to asked.storageUri),
            "image" to asked.image,
        )
        val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")
        val intent = ReleaseIntent(cluster.uid(name), from, "op-1")
        fun send() = service.create(
            ReleaseAttempt.create(alice, "serving-a", name, ModelRelease("r2", asked.storageUri, asked.image, ""), intent),
        )
        val first = send()
        val landed = note()
        val left = landed.first
        var now = landed.second
        assertThat(first.generation).describedAs(case).isEqualTo(left)
        for (step in steps) {
            fun edit(content: Content, moreReplicas: Int = 0) = cluster.editSpec(name) {
                it["replicas"] = (it["replicas"] as Number).toInt() + moreReplicas
                @Suppress("UNCHECKED_CAST")
                (it["model"] as MutableMap<String, Any?>)["storageUri"] = content.storageUri
                it["image"] = content.image
            }
            when (step) {
                Step.MODEL_EDITED -> edit(now.copy(storageUri = "stub://chat/edited"))
                Step.IMAGE_EDITED -> edit(now.copy(image = "engine:edited"))
                Step.BOTH_EDITED -> edit(Content("stub://chat/edited", "engine:edited"))
                Step.MODEL_REVERTED -> edit(now.copy(storageUri = before.storageUri))
                Step.IMAGE_REVERTED -> edit(now.copy(image = before.image))
                Step.BOTH_REVERTED -> edit(before)
                Step.MODEL_AS_SENT -> edit(now.copy(storageUri = asked.storageUri))
                Step.IMAGE_AS_SENT -> edit(now.copy(image = asked.image))
                Step.BOTH_AS_SENT -> edit(asked)
                Step.IMAGE_AS_SENT_MODEL_EDITED -> edit(Content("stub://chat/edited", asked.image))
                Step.MODEL_AS_SENT_IMAGE_EDITED -> edit(Content(asked.storageUri, "engine:edited"))
                Step.BOTH_AS_SENT_AND_REPLICAS -> edit(asked, moreReplicas = 1)
                Step.REPLICAS -> edit(now, moreReplicas = 1)
                Step.STATUS -> cluster.ready(name)
                Step.LATER_RELEASE -> {
                    cluster.ready(name)
                    val later = ModelRelease("later", "stub://chat/later-${held.size}", "", "")
                    service.create(ReleaseAttempt.create(alice, "serving-a", name, later, ReleaseIntent.NONE))
                }
            }
            now = note().second
        }
        val version = cluster.get(name).metadata.resourceVersion

        val retried = runCatching { send() }

        assertThat(cluster.get(name).metadata.resourceVersion).describedAs(case).isEqualTo(version)
        val answer = retried.getOrElse {
            assertThat(it).describedAs(case).isInstanceOf(ConcurrentReleaseException::class.java)
            return if (it.message!!.contains("outcome is unknown")) "unknown" else "refused as if nothing was written"
        }
        val at = held.getValue(answer.generation)
        assertThat(answer.generation == left || at == sent)
            .describedAs("$case: generation ${answer.generation}, left at $left, holds $at").isTrue()
        assertThat(mapOf("storageUri" to answer.current.storageUri, "image" to answer.current.image)).describedAs(case)
            .isEqualTo(mapOf("storageUri" to (at["model"] as Map<*, *>)["storageUri"], "image" to at["image"]))
        return "success"
    }

    /** Pins the spec's image alone; the annotations quote theirs with backslashes, and a webhook leaves those be. */
    private fun pin(tag: String): (String) -> String = { it.replace("\"image\":\"$tag\"", "\"image\":\"$PINNED\"") }

    /**
     * A replica whose updates pass a mutating admission step: a proxy before the apiserver that rewrites each PUT.
     * The apiserver then stores, compares and answers the admitted object, as it does behind a real webhook.
     */
    private fun admitting(mutate: (String) -> String): ModelReleaseServiceCoroutineStub =
        replica(config = admittingConfig(mutate))

    private fun admittingConfig(mutate: (String) -> String): Config {
        val upstream = client.configuration.masterUrl.trimEnd('/')
        val http = HttpClient.newHttpClient()
        val proxy = HttpServer.create(InetSocketAddress("127.0.0.1", 0), 0)
        proxy.createContext("/") { x ->
            val body = x.requestBody.readAllBytes().toString(Charsets.UTF_8)
            val sent = if (x.requestMethod == "PUT") mutate(body) else body
            tooManyAnnotations(sent).takeIf { x.requestMethod == "PUT" }?.let { refusal ->
                x.responseHeaders.add("Content-Type", "application/json")
                x.sendResponseHeaders(422, refusal.length.toLong())
                x.responseBody.use { it.write(refusal.toByteArray()) }
                return@createContext
            }
            val answer = http.send(
                HttpRequest.newBuilder(URI(upstream + x.requestURI)).header("Content-Type", "application/json")
                    .method(x.requestMethod, HttpRequest.BodyPublishers.ofString(sent)).build(),
                HttpResponse.BodyHandlers.ofByteArray(),
            )
            x.responseHeaders.add("Content-Type", "application/json")
            x.sendResponseHeaders(answer.statusCode(), if (answer.body().isEmpty()) -1 else answer.body().size.toLong())
            x.responseBody.use { it.write(answer.body()) }
        }
        proxy.start()
        replicas += AutoCloseable { proxy.stop(0) }
        return ConfigBuilder(client.configuration).withMasterUrl("http://127.0.0.1:${proxy.address.port}").build()
    }

    /** Long release names would otherwise fill the 256 KiB an object's annotations share, and refuse every later write. */
    @Test
    fun theRememberedOperationsStayBoundedInBytes() {
        val uid = cluster.uid()
        var last: Release? = null
        for (i in 1..8) {
            last = create("$i" + "n".repeat(6_000), uid, cluster.generation(), "op-$i")
            cluster.ready()
        }
        assertThat(cluster.get().metadata.annotations[OPERATIONS_ANNOTATION]!!.length).isLessThanOrEqualTo(32 * 1024)
        assertThat(create(last!!.current.releaseId, uid, last.generation - 1, "op-8")).isEqualTo(last)
    }

    /**
     * A caller that names an operation asks for at most once, so one that cannot be remembered is not started.
     * The same release without an ID asks for nothing that has to be remembered, and is written.
     */
    @Test
    fun anOperationTooLongToRememberIsRefusedAndTheReleaseWithoutAnIdIsNot() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        val version = cluster.get().metadata.resourceVersion
        val id = "n".repeat(40_000)

        val refused = statusOf { create(id, uid, gen, "op-1") }

        assertCode(refused, Status.Code.FAILED_PRECONDITION)
        assertThat(refused.description).contains("cannot be remembered").contains("nothing was written")
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)
        assertThat(create(id, uid, gen).generation).isEqualTo(gen + 1)
    }

    /**
     * Admission turns each release into no change, so every operation stays at the live generation and could be let
     * through on its retry.
     * None of them is forgotten: the seventeenth is refused instead, until the generation moves and makes them stale.
     */
    @Test
    fun anOperationAtTheLiveGenerationIsNeverForgotten() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v2"))
        val first = (0..15).map { pinning.sendImage("engine:v2", uid, gen, "op-$it") }.first()
        assertThat(cluster.generation()).isEqualTo(gen)
        val version = cluster.get().metadata.resourceVersion

        val refused = statusOf { pinning.sendImage("engine:v2", uid, gen, "op-16") }

        assertCode(refused, Status.Code.FAILED_PRECONDITION)
        assertThat(refused.description).contains("cannot be remembered").contains("nothing was written")
        // Admission lets the tag through by now, so a forgotten operation would be rolled out here.
        assertThat(stub.sendImage("engine:v2", uid, gen, "op-0")).isEqualTo(first)
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)

        // A release without an ID is not held up by them, and moves the generation past them all.
        create("r3")
        cluster.ready()
        assertThat(create("r4", uid, gen + 1, "op-16").operationId).isEqualTo("op-16")
        assertCode(statusOf { stub.sendImage("engine:v2", uid, gen, "op-0") }, Status.Code.ABORTED)
        assertThat(cluster.serves()).isEqualTo("stub://chat/r4")
    }

    /**
     * Another tool's annotation grows until the record of an operation at the live generation no longer fits beside it.
     * A release without an ID comes, admission turns it into no change, and the operation could still be let through.
     * Its result gives way, and that it was written does not.
     */
    @Test
    fun anOperationAtTheLiveGenerationIsKnownWhenItsResultNoLongerFits() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v2"))
        pinning.sendImage("engine:v2", uid, gen, "op-1")
        fill("chat", ANNOTATION_LIMIT - 8 * 1024)
        pinning.sendImage("engine:v2", "", 0, "")
        assertThat(cluster.generation()).isEqualTo(gen)
        val version = cluster.get().metadata.resourceVersion

        val refused = statusOf { stub.sendImage("engine:v2", uid, gen, "op-1") }

        assertCode(refused, Status.Code.ABORTED)
        assertThat(refused.description).contains("outcome is unknown")
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)
        assertCode(statusOf { stub.sendImage("engine:v3", uid, gen, "op-1") }, Status.Code.INVALID_ARGUMENT)
    }

    /**
     * The history is measured before admission runs, and a webhook that adds an annotation comes after.
     * What it usually adds fits into the room the history leaves free, and for more than that the release is sent again
     * without the operations whose retry is stale anyway.
     */
    @Test
    fun aReleaseIsNotRefusedForTheHistoryWhenAWebhookAddsAnAnnotation() {
        for ((name, added) in listOf("small" to 10 * 1024, "large" to 40 * 1024)) {
            cluster.deployment(name)
            val uid = cluster.uid(name)
            for (i in 1..12) {
                runBlocking { stub.send("m$i" + "n".repeat(900), uid, cluster.generation(name), "op-$i", name = name) }
                cluster.ready(name)
            }
            val history = cluster.get(name).metadata.annotations[OPERATIONS_ANNOTATION]!!.length
            assertThat(history).isGreaterThan(24 * 1024)
            // The webhook's own annotation fits beside everything but the history.
            fill(name, ANNOTATION_LIMIT - annotationBytes(name) + history - added - 4 * 1024)
            val gen = cluster.generation(name)
            val puts = AtomicInteger()
            val adding = admitting { puts.incrementAndGet(); annotate(it, "example.com/webhook", "w".repeat(added)) }

            val written = runBlocking { adding.send("last", "", 0, "", name = name) }

            assertThat(written.generation).describedAs(name).isEqualTo(gen + 1)
            assertThat(cluster.serves(name)).isEqualTo("stub://chat/last")
            assertThat(puts.get()).describedAs("$name: updates sent").isEqualTo(if (name == "small") 1 else 2)
        }
    }

    /**
     * Sent again without the history, the update still carries the IDs whose retry could be let through.
     * Where not even those fit, it is the object that has no room, so a release without an ID is told that and not that
     * its request is invalid; with nothing kept for others, the annotations are too long by themselves.
     */
    @Test
    fun anUpdateSentAgainKeepsTheOperationsThatAreStillNeeded() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val added = AtomicInteger()
        val updates = AtomicInteger()
        val pinning = admitting {
            updates.incrementAndGet()
            annotate(pin("engine:v2")(it), "example.com/webhook", "w".repeat(added.get()))
        }
        for (i in 1..8) {
            pinning.sendImage("engine:v2", uid, gen, "op-$i")
        }
        val history = cluster.get().metadata.annotations[OPERATIONS_ANNOTATION]!!.length
        fill("chat", ANNOTATION_LIMIT - annotationBytes("chat") + history - 40 * 1024 - 2 * 1024)
        added.set(40 * 1024)
        updates.set(0)

        pinning.sendImage("engine:v2", "", 0, "")

        assertThat(updates.get()).isEqualTo(2)
        val version = cluster.get().metadata.resourceVersion
        for (i in 1..8) {
            assertCode(statusOf { stub.sendImage("engine:v2", uid, gen, "op-$i") }, Status.Code.ABORTED)
        }
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)

        // A hundred bytes past what is left beside the IDs, which take more than that themselves.
        added.addAndGet(ANNOTATION_LIMIT - annotationBytes("chat") + 100)
        assertCode(statusOf { pinning.sendImage("engine:v2", "", 0, "") }, Status.Code.FAILED_PRECONDITION)
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)
        cluster.edit { it.metadata.annotations.remove(OPERATIONS_ANNOTATION) }
        added.set(60 * 1024)
        assertCode(statusOf { pinning.sendImage("engine:v2", "", 0, "") }, Status.Code.INVALID_ARGUMENT)
    }

    /**
     * The room was enough when it was measured, and a webhook then added more than the reserve.
     * The object is what refuses this, and the same request without its ID goes through, so it is not an invalid one.
     */
    @Test
    fun anOperationForWhichAdmissionLeavesNoRoomIsRefusedAsAStateOfTheObject() {
        cluster.deployment("plain")
        runBlocking { stub.send("r2", cluster.uid("plain"), cluster.generation("plain"), "op-1", name = "plain") }
        fill("chat", ANNOTATION_LIMIT - HEADROOM - annotationBytes("plain"))
        val uid = cluster.uid()
        val gen = cluster.generation()
        val version = cluster.get().metadata.resourceVersion
        // More than leaving out the note of what served would give back.
        val added = HEADROOM + noteBytes("plain") + 100
        val adding = admitting { annotate(it, "example.com/webhook", "w".repeat(added)) }

        val refused = statusOf { runBlocking { adding.send("r2", uid, gen, "op-1") } }

        assertCode(refused, Status.Code.FAILED_PRECONDITION)
        assertThat(refused.description).contains("cannot be remembered").contains("nothing was written")
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)
        assertThat(runBlocking { adding.send("r2", uid, gen, "") }.generation).isEqualTo(gen + 1)
    }

    /**
     * The namespace is handed to another tenant while the write reads the object.
     * How many operations the object holds and its generation are the new tenant's then, so the refusal that names them
     * must not reach the old one.
     */
    @Test
    fun aFullHistoryIsNotShownToATenantThatLostTheNamespace() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v2"))
        repeat(16) { pinning.sendImage("engine:v2", uid, gen, "op-$it") }
        val reads = AtomicInteger()
        // The second read is the check after the service's own read of the object.
        val service = ModelReleaseService(KubernetesInferenceDeployments(client), losingTheNamespaceAfter(2, reads), journal, TestAccess.byRole())
        val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")

        assertThatThrownBy {
            val r2 = ModelRelease("r2", "stub://chat/r2", "", "")
            service.create(ReleaseAttempt.create(alice, "serving-a", "chat", r2, ReleaseIntent(uid, gen, "op-16")))
        }.isInstanceOf(ReleaseDeniedException::class.java)
        assertThat(reads.get()).isEqualTo(3)
    }

    /**
     * The apiserver refused the first update for its annotations, and the namespace is handed over before the second.
     * The second is another write, so it needs the check that every write has just before it is sent.
     */
    @Test
    fun anUpdateIsNotSentAgainForATenantThatLostTheNamespace() {
        for (i in 1..12) {
            create("m$i" + "n".repeat(900), cluster.uid(), cluster.generation(), "op-$i")
            cluster.ready()
        }
        val history = cluster.get().metadata.annotations[OPERATIONS_ANNOTATION]!!.length
        fill("chat", ANNOTATION_LIMIT - annotationBytes("chat") + history - 44 * 1024)
        val version = cluster.get().metadata.resourceVersion
        val updates = AtomicInteger()
        val adding = KubernetesClientBuilder().withConfig(
            admittingConfig {
                updates.incrementAndGet()
                annotate(it, "example.com/webhook", "w".repeat(40 * 1024))
            },
        ).build().also { replicas += it }
        val reads = AtomicInteger()
        // The third read is the check before the first update.
        val service = ModelReleaseService(KubernetesInferenceDeployments(adding), losingTheNamespaceAfter(3, reads), journal, TestAccess.byRole())
        val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")

        assertThatThrownBy {
            val r2 = ModelRelease("r2", "stub://chat/r2", "", "")
            service.create(ReleaseAttempt.create(alice, "serving-a", "chat", r2, ReleaseIntent.NONE))
        }.isInstanceOf(ReleaseDeniedException::class.java)

        assertThat(updates.get()).isEqualTo(1)
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)
    }

    /** The same for an admin, who may write for the new owner as well, but not under the record made for the old one. */
    @Test
    fun anAdminsUpdateIsNotSentAgainAfterTheNamespaceChangedOwner() {
        for (i in 1..12) {
            create("m$i" + "n".repeat(900), cluster.uid(), cluster.generation(), "op-$i")
            cluster.ready()
        }
        val history = cluster.get().metadata.annotations[OPERATIONS_ANNOTATION]!!.length
        fill("chat", ANNOTATION_LIMIT - annotationBytes("chat") + history - 44 * 1024)
        val version = cluster.get().metadata.resourceVersion
        val updates = AtomicInteger()
        val adding = KubernetesClientBuilder().withConfig(
            admittingConfig {
                updates.incrementAndGet()
                annotate(it, "example.com/webhook", "w".repeat(40 * 1024))
            },
        ).build().also { replicas += it }
        val live = KubernetesTenantNamespaces(client)
        val changing = object : TenantNamespaces by live {
            override fun namespace(namespace: String): Optional<TenantNamespaces.Namespace> =
                if (updates.get() > 0) Optional.of(TenantNamespaces.Namespace("team-b", false)) else live.namespace(namespace)
        }
        val service = ModelReleaseService(KubernetesInferenceDeployments(adding), changing, silent, TestAccess.byRole())
        val root = Caller("root", "", Role.ADMIN, null)

        assertThatThrownBy {
            val r2 = ModelRelease("r2", "stub://chat/r2", "", "")
            service.create(ReleaseAttempt.create(root, "serving-a", "chat", r2, ReleaseIntent.NONE))
        }.isInstanceOf(ConcurrentReleaseException::class.java).hasMessageContaining("owner")

        assertThat(updates.get()).isEqualTo(1)
        assertThat(cluster.get().metadata.resourceVersion).isEqualTo(version)
    }

    /** The tenant's policies, whose policy for team-a is gone after the read with this number. */
    private fun losingTheNamespaceAfter(read: Int, reads: AtomicInteger): TenantNamespaces {
        val live = KubernetesTenantNamespaces(client)
        return object : TenantNamespaces by live {
            override fun read(): TenantNamespaces.Policies {
                val snapshot = live.read()
                if (reads.incrementAndGet() == read) {
                    client.genericKubernetesResources(GPU_QUOTA_POLICIES).withName("team-a").delete()
                }
                return snapshot
            }
        }
    }

    /**
     * Every way admission can treat one write: each of this API's three annotations kept, dropped, or rewritten in its
     * name or in its models, with the spec kept, put back or changed, for a release and a rollback, with and without an
     * operation ID.
     *
     * The oracle is the object as it is stored after each step, and the name each generation was given when it was
     * made.
     * No answer, first or retried, may name another release, model or generation than that.
     * No operation is written twice unless admission took or changed its record.
     */
    @Test
    fun everyAnswerDescribesTheObjectWhateverAdmissionDidToTheWrite() {
        val seen = HashMap<String, Int>()
        val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")
        val clean = ModelReleaseService(KubernetesInferenceDeployments(client), KubernetesTenantNamespaces(client), silent, TestAccess.byRole())
        val step = AtomicReference<(ObjectNode) -> Unit> { }
        val admitted = KubernetesClientBuilder().withConfig(
            admittingConfig { body -> MAPPER.writeValueAsString((MAPPER.readTree(body) as ObjectNode).also { step.get()(it) }) },
        ).build().also { replicas += it }
        val service = ModelReleaseService(KubernetesInferenceDeployments(admitted), KubernetesTenantNamespaces(admitted), silent, TestAccess.byRole())
        val treatments = Treatment.entries
        val specs = treatments - Treatment.MODELS_REWRITTEN
        for (release in treatments) for (previous in treatments) for (operations in treatments) for (spec in specs) {
            for (rollback in listOf(false, true)) for (named in listOf(true, false)) {
                val case = "release $release, previous $previous, operations $operations, spec $spec, " +
                    "${if (rollback) "rollback" else "create"}, ${if (named) "with" else "without"} an ID"
                cluster.deployment("f")
                val uid = cluster.uid("f")
                clean.create(ReleaseAttempt.create(alice, "serving-a", "f", ModelRelease("r1", "stub://chat/m1", "", ""), ReleaseIntent.NONE))
                cluster.ready("f")
                clean.create(ReleaseAttempt.create(alice, "serving-a", "f", ModelRelease("r2", "stub://chat/m2", "", ""), ReleaseIntent.NONE))
                cluster.ready("f")
                val before = MAPPER.valueToTree<ObjectNode>(cluster.get("f").additionalProperties["spec"])
                val from = cluster.generation("f")
                val asked = if (rollback) "r1" else "r3"
                step.set { o ->
                    when (spec) {
                        Treatment.KEPT -> {}
                        Treatment.DROPPED -> o.set<ObjectNode>("spec", before)
                        else -> (o["spec"]["model"] as ObjectNode).put("storageUri", "stub://changed/m")
                    }
                    val annotations = o["metadata"]["annotations"] as ObjectNode
                    for ((key, treatment) in listOf(
                        RELEASE_ANNOTATION to release, PREVIOUS_RELEASE_ANNOTATION to previous, OPERATIONS_ANNOTATION to operations,
                    )) {
                        val value = annotations[key]?.asText() ?: continue
                        when (treatment) {
                            Treatment.KEPT -> {}
                            Treatment.DROPPED -> annotations.remove(key)
                            Treatment.REWRITTEN ->
                                annotations.put(key, value.replaceFirst(Regex("\"id\":\"[^\"]*\""), "\"id\":\"forged\""))
                            Treatment.MODELS_REWRITTEN -> annotations.put(key, value.replace("stub://chat/", "stub://forged/"))
                        }
                    }
                }
                // The name of what served is held by the release annotation, and for a release by the rollback target.
                val lost = release == Treatment.DROPPED ||
                    !rollback && (previous == Treatment.DROPPED || previous == Treatment.REWRITTEN)
                val names = mutableMapOf(from to if (lost) "" else "r2")
                names[from + 1] = when {
                    release == Treatment.DROPPED || release == Treatment.MODELS_REWRITTEN || spec == Treatment.REWRITTEN -> ""
                    release == Treatment.REWRITTEN -> "forged"
                    else -> asked
                }
                fun describes(answer: ReleaseResult, held: Map<Long, String>, what: String) {
                    assertThat(answer.current.storageUri).describedAs("$case: $what, model").isEqualTo(held[answer.generation])
                    assertThat(answer.current.id).describedAs("$case: $what, name").isEqualTo(names[answer.generation])
                }
                val intent = if (named) ReleaseIntent(uid, from, "op-1") else ReleaseIntent.NONE
                fun send() = if (rollback) {
                    service.rollback(ReleaseAttempt.rollback(alice, "serving-a", "f", intent))
                } else {
                    service.create(ReleaseAttempt.create(alice, "serving-a", "f", ModelRelease("r3", "stub://chat/m3", "", ""), intent))
                }

                val first = send()

                val held = mutableMapOf(cluster.generation("f") to cluster.serves("f"))
                assertThat(first.generation).describedAs("$case: first").isEqualTo(cluster.generation("f"))
                describes(first, held, "first")
                if (named) {
                    val version = cluster.get("f").metadata.resourceVersion
                    // Admission lets everything through by now, so whatever is sent again would be applied.
                    step.set { }
                    val again = runCatching { send() }
                    if (operations == Treatment.KEPT || operations == Treatment.MODELS_REWRITTEN) {
                        assertThat(cluster.get("f").metadata.resourceVersion).describedAs("$case: written again").isEqualTo(version)
                        again.onSuccess {
                            describes(it, held, "retry")
                            assertThat(first.operationId).describedAs("$case: echo").isEqualTo("op-1")
                        }.onFailure {
                            assertThat(it).describedAs(case).isInstanceOf(ConcurrentReleaseException::class.java)
                            assertThat(first.operationId).describedAs("$case: echo").isEmpty()
                        }
                        // A later release stores what it saw, and the answer after it is held to the same.
                        cluster.ready("f")
                        clean.create(ReleaseAttempt.create(alice, "serving-a", "f", ModelRelease("r9", "stub://chat/m9", "", ""), ReleaseIntent.NONE))
                        val later = cluster.get("f").metadata.resourceVersion
                        val afterwards = runCatching { send() }
                        assertThat(cluster.get("f").metadata.resourceVersion).describedAs("$case: written later").isEqualTo(later)
                        assertThat(afterwards.isSuccess).describedAs("$case: answered later").isEqualTo(again.isSuccess)
                        afterwards.onSuccess { assertThat(it).describedAs(case).isEqualTo(again.getOrThrow()) }
                        seen.merge(if (again.isSuccess) "answered" else "unknown", 1, Int::plus)
                    } else {
                        // Its record is gone or another's, and what is written now is an operation of its own.
                        seen.merge("record gone", 1, Int::plus)
                    }
                }
                cluster.delete("f")
                while (mockServer.takeRequest(0, TimeUnit.MILLISECONDS) != null) {
                    // Nothing here reads them.
                }
            }
        }
        assertThat(seen.keys).containsExactlyInAnyOrder("answered", "unknown", "record gone")
        assertThat(seen.values.sum()).isEqualTo(4 * 4 * 4 * 3 * 2)
    }

    /**
     * What admission does with one annotation, or with the spec, where dropped means put back as it was.
     * An annotation is rewritten in the first name it holds, or in every model.
     */
    private enum class Treatment { KEPT, DROPPED, REWRITTEN, MODELS_REWRITTEN }

    /** Two releases that admission turns into no change leave the model that serves under the name it was released by. */
    @Test
    fun aModelKeepsItsNameThroughReleasesThatChangeNothing() {
        cluster.editSpec { it["image"] = PINNED }
        cluster.ready()
        create("r2")
        cluster.ready()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val pinning = admitting(pin("engine:v2"))

        for (op in listOf("op-1", "op-2", "")) {
            val noChange = pinning.sendImage("engine:v2", if (op == "") "" else uid, if (op == "") 0 else gen, op, storage = "stub://chat/r2", id = "x")
            assertThat(noChange.generation).isEqualTo(gen)
            assertThat(noChange.current.releaseId).describedAs(op).isEqualTo("r2")
        }
        assertThat(create("r3").previous.releaseId).isEqualTo("r2")

        // An edit brings the same model back at a later generation, and nobody released it under that name.
        cluster.editSpec {
            @Suppress("UNCHECKED_CAST")
            (it["model"] as MutableMap<String, Any?>)["storageUri"] = "stub://chat/r2"
        }
        cluster.ready()
        val r4 = create("r4")
        assertThat(r4.previous.storageUri).isEqualTo("stub://chat/r2")
        assertThat(r4.previous.releaseId).isEmpty()
    }

    /**
     * A caller that uses nothing new gets no new refusal: what fitted beside each other before still does, to the byte.
     * Release names have no bound of their own, so two long ones take most of what the apiserver allows.
     */
    @Test
    fun aReleaseWithoutAnIdFitsWhereItsTwoRecordsFit() {
        val limited = admitting { it }
        val a = "a".repeat(100_000)
        val b = "b".repeat(100_000)
        limited.sendImage("", "", 0, "", storage = "stub://chat/r2", id = a)
        cluster.ready()

        assertThat(limited.sendImage("", "", 0, "", storage = "stub://chat/r3", id = b).previous.releaseId).isEqualTo(a)
        val back = runBlocking {
            limited.rollbackRelease(
                rollbackReleaseRequest {
                    deployment = deploymentRef {
                        namespace = "serving-a"
                        name = "chat"
                    }
                },
                signedIn("alice"),
            )
        }
        assertThat(back.current.releaseId).isEqualTo(a)
    }

    /**
     * Another tool's annotation leaves exactly the bytes the release and its rollback target take.
     * What this API adds for its own answers must then stay out, also where a webhook takes the room after it was
     * measured.
     */
    @Test
    fun whatThisApiAddsForItselfNeverRefusesARelease() {
        for ((name, webhook) in listOf("full" to 0, "webhook" to 20 * 1024)) {
            cluster.deployment(name)
            runBlocking { stub.send("r2", "", 0, "", name = name) }
            cluster.ready(name)
            // The two records of a release named as this one is, without anything kept beside them.
            val plain = annotationBytes(name) - noteBytes(name)
            val key = "example.com/webhook"
            fill(name, ANNOTATION_LIMIT - plain - (if (webhook == 0) 0 else webhook + key.length) - 8)
            val updates = AtomicInteger()
            val adding = admitting {
                updates.incrementAndGet()
                if (webhook == 0) it else annotate(it, key, "w".repeat(webhook))
            }

            assertThat(runBlocking { adding.send("r3", "", 0, "", name = name) }.current.releaseId).describedAs(name).isEqualTo("r3")
            // Without the webhook the room is known, so the note is left out at once and nothing is refused first.
            assertThat(updates.get()).describedAs("$name: updates sent").isEqualTo(if (webhook == 0) 1 else 2)
        }
    }

    /** The room is counted in bytes, and a name outside ASCII takes more of them than it has characters. */
    @Test
    fun aNameOutsideAsciiIsMeasuredInBytes() {
        stub.sendImage("", "", 0, "", storage = "stub://chat/r2", id = "\u00e9".repeat(4_000))
        cluster.ready()
        // After the rollback one short record is left, and beside it room for the name in characters and not in bytes.
        fill("chat", ANNOTATION_LIMIT - HEADROOM - 6_000 - 1_000)
        val updates = AtomicInteger()
        val adding = admitting {
            updates.incrementAndGet()
            annotate(it, "example.com/webhook", "w".repeat(HEADROOM - 1_000))
        }

        runBlocking {
            adding.rollbackRelease(
                rollbackReleaseRequest {
                    deployment = deploymentRef {
                        namespace = "serving-a"
                        name = "chat"
                    }
                },
                signedIn("alice"),
            )
        }

        assertThat(updates.get()).isEqualTo(1)
        assertThat(cluster.serves()).isEqualTo("stub://chat/r1")
    }

    /** What the note of the release that served takes inside the release annotation. */
    private fun noteBytes(name: String): Int {
        val value = cluster.get(name).metadata.annotations.getValue(RELEASE_ANNOTATION)
        val record = MAPPER.readTree(value) as ObjectNode
        record.remove("standing")
        return value.toByteArray().size - MAPPER.writeValueAsBytes(record).size
    }

    /**
     * Admission put the spec back and rewrote the model wherever our annotation names it.
     * What serves is in the spec, so no answer and no later rollback target may take a model from the annotation.
     */
    @Test
    fun aModelIsNeverTakenFromTheAnnotation() {
        create("r2")
        cluster.ready()
        val before = MAPPER.writeValueAsString(cluster.get().additionalProperties["spec"])
        val forging = admitting { body ->
            val o = MAPPER.readTree(body) as ObjectNode
            o.set<ObjectNode>("spec", MAPPER.readTree(before))
            val annotations = o["metadata"]["annotations"] as ObjectNode
            for (key in listOf(RELEASE_ANNOTATION, PREVIOUS_RELEASE_ANNOTATION)) {
                annotations.put(key, annotations[key].asText().replace("stub://chat/r2", "stub://forged/r2"))
            }
            MAPPER.writeValueAsString(o)
        }

        val first = runBlocking { forging.send("r3", "", 0, "") }

        assertThat(first.generation).isEqualTo(cluster.generation())
        assertThat(first.current.storageUri).isEqualTo("stub://chat/r2")
        assertThat(create("r4").previous.storageUri).isEqualTo("stub://chat/r2")
    }

    /** A negative generation names no release, and a rollback answered that with ABORTED before it had an operation ID. */
    @Test
    fun aRollbackExpectingANegativeGenerationIsAbortedAsItWas() {
        create("r2")
        assertCode(statusOf { rollback(generation = -1) }, Status.Code.ABORTED)
        assertCode(statusOf { rollback(uid = cluster.uid(), generation = -1, operation = "op-1") }, Status.Code.INVALID_ARGUMENT)
    }

    /**
     * Random histories of releases with and without an ID, edits, other tools' annotations and an admission that
     * changes its mind, with every operation retried at random moments and again at the end.
     *
     * The oracle is the list of operations that were written once, which no rule under test sees.
     * None may ever be written again, a refusal may write nothing, and a release without an ID may not be refused for
     * what others left on the object.
     * The one exception is an operation at the live generation whose record admission took off an update, its own or a
     * later one; one whose retry is stale is held to the rule even then.
     */
    @Test
    fun noOperationIsEverWrittenTwice() {
        val seen = HashMap<String, Int>()
        val pinned = AtomicBoolean()
        val added = AtomicInteger()
        val stripping = AtomicBoolean()
        val admitted = KubernetesClientBuilder().withConfig(
            admittingConfig {
                val image = if (pinned.get()) pin("engine:v2")(it) else it
                val kept = if (stripping.get()) image.replace("$OPERATIONS_ANNOTATION\"", "example.com/stripped\"") else image
                if (added.get() == 0) kept else annotate(kept, "example.com/webhook", "w".repeat(added.get()))
            },
        ).build().also { replicas += it }
        val service = ModelReleaseService(KubernetesInferenceDeployments(admitted), KubernetesTenantNamespaces(admitted), silent, TestAccess.byRole())
        val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")
        fun count(what: String) = seen.merge(what, 1, Int::plus)
        for (seed in 1..40) {
            val random = Random(seed)
            cluster.deployment("q", image = PINNED)
            pinned.set(true)
            added.set(0)
            stripping.set(false)
            val written = LinkedHashMap<String, Pair<ModelRelease, ReleaseIntent>>()
            fun version() = cluster.get("q").metadata.resourceVersion
            fun retry(op: String) {
                val (release, intent) = written.getValue(op)
                val before = version()
                val again = runCatching { service.create(ReleaseAttempt.create(alice, "serving-a", "q", release, intent)) }
                assertThat(version()).describedAs("seed $seed: $op was written again").isEqualTo(before)
                again.onFailure { assertThat(it).describedAs("seed $seed, $op").isInstanceOf(ConcurrentReleaseException::class.java) }
                count(if (again.isSuccess) "retry answered" else "retry unknown")
                if (again.isFailure && !cluster.get("q").metadata.annotations[OPERATIONS_ANNOTATION].orEmpty().contains("\"$op\"")) {
                    count("retry of a forgotten one")
                }
            }
            fun forgetStripped() {
                val generation = cluster.generation("q")
                if (stripping.get() && written.values.removeIf { it.second.expectedGeneration == generation }) {
                    count("stripped")
                }
            }
            for (step in 1..45) {
                val live = cluster.get("q")
                // Mostly the tag that admission can turn into no change, so operations pile up at one generation.
                val release = if (random.nextInt(8) == 0) {
                    ModelRelease("s$step", "stub://chat/s$step", "", "")
                } else {
                    ModelRelease("s$step", "", "engine:v2", "").let { ModelRelease(it.id, cluster.serves(live), it.image, "") }
                }
                val before = live.metadata.resourceVersion
                when (random.nextInt(13)) {
                    in 0..5 -> {
                        val intent = ReleaseIntent(live.metadata.uid, live.metadata.generation, "op-$step")
                        runCatching { service.create(ReleaseAttempt.create(alice, "serving-a", "q", release, intent)) }
                            .onSuccess {
                                written["op-$step"] = release to intent
                                forgetStripped()
                            }
                            .onFailure {
                                assertThat(version()).describedAs("seed $seed, step $step: ${it.message}").isEqualTo(before)
                                count(if (it.message!!.contains("cannot be remembered")) "not started" else it.javaClass.simpleName)
                            }
                    }
                    6 -> runCatching { service.create(ReleaseAttempt.create(alice, "serving-a", "q", release, ReleaseIntent.NONE)) }
                        .onSuccess {
                            count("without an ID")
                            forgetStripped()
                        }
                        .onFailure {
                            assertThat(it).describedAs("seed $seed, step $step").isInstanceOf(ReleaseUnchangedException::class.java)
                        }
                    7 -> {
                        cluster.edit("q") { it.metadata.annotations?.remove("example.com/other") }
                        val others = listOf(1_000, 100_000, 210_000, 230_000, 236_000)[random.nextInt(5)]
                        fill("q", others)
                        // What the webhook adds still fits beside the others, so only the history can be too much.
                        if (others > 210_000) added.set(minOf(added.get(), 9_000))
                    }
                    8 -> pinned.set(random.nextInt(3) != 0)
                    9 -> {
                        val others = cluster.get("q").metadata.annotations.orEmpty()["example.com/other"].orEmpty()
                        added.set(listOf(0, 9_000, if (others.toByteArray().size > 210_000) 2_000 else 40_000)[random.nextInt(3)])
                    }
                    11 -> stripping.set(random.nextInt(4) == 0)
                    10 -> if (random.nextInt(3) == 0) cluster.editSpec("q") { it["image"] = PINNED }
                    else -> written.keys.randomOrNull(random)?.let(::retry)
                }
                cluster.ready("q")
            }
            written.keys.toList().forEach(::retry)
            cluster.delete("q")
            while (mockServer.takeRequest(0, TimeUnit.MILLISECONDS) != null) {
                // Nothing here reads them.
            }
        }
        // Each of these has to have been met, or the rule was not tried.
        assertThat(seen.keys).contains(
            "retry answered", "retry unknown", "retry of a forgotten one", "not started", "without an ID", "stripped",
        )
    }

    /**
     * Other tools' annotations share the 256 KiB the apiserver allows an object, counted in bytes of keys and values.
     * The history takes only what they leave beside a fixed reserve, to the byte: where the operation just fits it is
     * written, and with one byte less room it is refused and nothing is.
     */
    @Test
    fun anOperationIsWrittenOnlyWhereItsRecordFitsBesideOtherAnnotations() {
        cluster.deployment("plain")
        runBlocking { stub.send("r2", cluster.uid("plain"), cluster.generation("plain"), "op-1", name = "plain") }
        // The note of what served is for answers alone, so the record of an operation does not wait for its room.
        val room = ANNOTATION_LIMIT - HEADROOM - annotationBytes("plain") + noteBytes("plain")

        cluster.deployment("fits")
        fill("fits", room)
        val uid = cluster.uid("fits")
        val gen = cluster.generation("fits")
        val written = runBlocking { stub.send("r2", uid, gen, "op-1", name = "fits") }
        assertThat(annotationBytes("fits")).isEqualTo(ANNOTATION_LIMIT - HEADROOM)
        assertThat(written.operationId).isEqualTo("op-1")
        assertThat(runBlocking { stub.send("r2", uid, gen, "op-1", name = "fits") }).isEqualTo(written)

        cluster.deployment("short")
        fill("short", room + 1)
        val version = cluster.get("short").metadata.resourceVersion
        assertCode(
            statusOf { runBlocking { stub.send("r2", cluster.uid("short"), cluster.generation("short"), "op-1", name = "short") } },
            Status.Code.FAILED_PRECONDITION,
        )
        assertThat(cluster.get("short").metadata.resourceVersion).isEqualTo(version)
        assertThat(runBlocking { stub.send("r2", "", 0, "", name = "short") }.current.releaseId).isEqualTo("r2")
    }

    /** The oldest go first, and no release is refused for the history, whether it names an operation or not. */
    @Test
    fun theOldestOperationsGiveWayFirstAndAnyReleaseIsStillWritten() {
        val uid = cluster.uid()
        val start = cluster.generation()
        for (i in 1..3) {
            create("m$i", uid, cluster.generation(), "op-$i")
            cluster.ready()
        }
        // Room for about two and a half of the three writes, and the next release is remembered as one more.
        val history = cluster.get().metadata.annotations[OPERATIONS_ANNOTATION]!!.length
        fill("chat", ANNOTATION_LIMIT - HEADROOM - annotationBytes("chat") + history / 6)

        create("plain")
        cluster.ready()

        assertThat(cluster.serves()).isEqualTo("stub://chat/plain")
        assertThat(annotationBytes("chat")).isLessThanOrEqualTo(ANNOTATION_LIMIT - HEADROOM)
        assertThat(create("m3", uid, start + 2, "op-3").current.releaseId).isEqualTo("m3")
        assertCode(statusOf { create("m1", uid, start, "op-1") }, Status.Code.ABORTED)

        // With no room for any of them the list goes as a whole.
        cluster.edit { it.metadata.annotations.remove("example.com/other") }
        fill("chat", ANNOTATION_LIMIT - 4 * 1024)
        create("last")
        assertThat(cluster.serves()).isEqualTo("stub://chat/last")
        assertThat(cluster.get().metadata.annotations).doesNotContainKey(OPERATIONS_ANNOTATION)
        assertCode(statusOf { create("m3", uid, start + 2, "op-3") }, Status.Code.ABORTED)
    }

    /** What the apiserver adds up (TotalAnnotationSizeLimitB): the UTF-8 bytes of every key and value. */
    private fun annotationBytes(name: String): Int =
        cluster.get(name).metadata.annotations.orEmpty().entries.sumOf { it.key.toByteArray().size + it.value.toByteArray().size }

    /** One more annotation on the object as a mutating webhook would add it to the update. */
    private fun annotate(body: String, key: String, value: String): String {
        val o = MAPPER.readTree(body) as ObjectNode
        (o["metadata"] as ObjectNode).withObjectProperty("annotations").put(key, value)
        return MAPPER.writeValueAsString(o)
    }

    /**
     * The answer of an apiserver whose ValidateAnnotationsSize refuses the update, or null when it does not.
     * The mock apiserver stores annotations of any size.
     */
    private fun tooManyAnnotations(body: String): String? {
        val annotations = MAPPER.readTree(body).path("metadata").path("annotations")
        val size = annotations.fields().asSequence().sumOf { it.key.toByteArray().size + it.value.asText().toByteArray().size }
        val message = "metadata.annotations: Too long: may not be more than 262144 bytes"
        return if (size <= ANNOTATION_LIMIT) {
            null
        } else {
            """{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Invalid","code":422,"message":"$message",""" +
                """"details":{"causes":[{"reason":"FieldValueTooLong","message":"$message","field":"metadata.annotations"}]}}"""
        }
    }

    /** Adds another tool's annotation of [bytes] bytes, key included, half of it in two-byte characters. */
    private fun fill(name: String, bytes: Int) = cluster.edit(name) {
        val key = "example.com/other"
        val wide = bytes / 4
        val value = "\u00e9".repeat(wide) + "x".repeat(bytes - key.length - 2 * wide)
        it.metadata.annotations = (it.metadata.annotations ?: mutableMapOf()).also { a -> a[key] = value }
    }

    /**
     * A record edited by hand is not an answer; the precondition then refuses the retry.
     * A rollback target that is missing or misshapen counts as an edit, because one the operation did not keep is
     * written as null.
     */
    @Test
    fun aRetryOnAnEditedRecordIsAborted() {
        val previous = Regex("\"previous\":\\{[^}]*}")
        val edits = mapOf<String, (String) -> String>(
            "no-image" to { it.replace("\"image\":\"engine:v1\",", "") },
            "previous-is-a-string" to { it.replace(previous, "\"previous\":\"r1\"") },
            "previous-is-gone" to { it.replace(previous, "\"other\":1") },
        )
        for ((name, edit) in edits) {
            cluster.deployment(name)
            val uid = cluster.uid(name)
            val gen = cluster.generation(name)
            runBlocking { stub.send("r2", uid, gen, "op-1", name = name) }
            cluster.ready(name)
            // A later release stores the answer, so from here on it is the record alone that is read.
            runBlocking { stub.send("r3", "", 0, "", name = name) }
            cluster.edit(name) {
                val a = it.metadata.annotations
                val edited = edit(a[OPERATIONS_ANNOTATION]!!)
                assertThat(edited).describedAs(name).isNotEqualTo(a[OPERATIONS_ANNOTATION])
                a[OPERATIONS_ANNOTATION] = edited
            }

            assertCode(statusOf { runBlocking { stub.send("r2", uid, gen, "op-1", name = name) } }, Status.Code.ABORTED)
            assertThat(cluster.generation(name)).isEqualTo(gen + 2)
        }
    }

    /** A copy of the object carries the annotation but is another object, so nothing on it was done by this operation. */
    @Test
    fun anOperationCopiedFromAnotherObjectIsNotReplayed() {
        create("r2", cluster.uid(), cluster.generation(), "op-1")
        val copied = cluster.get().metadata.annotations
        cluster.delete()
        cluster.deployment()
        cluster.edit { it.metadata.annotations = copied }
        // A release without an operation ID rewrites the record of who the annotations belong to.
        create("r2")
        cluster.ready()

        val r = create("r3", cluster.uid(), cluster.generation(), "op-1")

        assertThat(r.current.storageUri).isEqualTo("stub://chat/r3")
        assertThat(cluster.serves()).isEqualTo("stub://chat/r3")
    }
}
