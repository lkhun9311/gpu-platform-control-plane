package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import com.fasterxml.jackson.databind.ObjectMapper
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
import io.github.lkhun9311.gpuaas.controlapi.grpc.basic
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
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseIntent
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesInferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.OPERATIONS_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.PREVIOUS_RELEASE_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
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
import java.util.concurrent.atomic.AtomicInteger
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired

private const val PINNED = "engine@sha256:0a51ea5b"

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
        val releases = ModelReleaseService(wrap(KubernetesInferenceDeployments(own)), KubernetesTenantNamespaces(own))
        val service = ModelReleaseGrpcService(
            releases, ClusterCalls(Duration.ofSeconds(10)), Duration.ofSeconds(20), Duration.ofMillis(20),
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
        basic(user),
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
            basic("alice"),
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
        pinning.sendImage("engine:v2", uid, gen, "op-1")
        cluster.editSpec { it["image"] = "engine:edited" }
        assertThat(cluster.generation()).isEqualTo(gen + 1)

        assertCode(statusOf { pinning.sendImage("engine:v2", uid, gen, "op-1") }, Status.Code.ABORTED)
        assertThat(cluster.generation()).isEqualTo(gen + 1)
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
    ): Release = runBlocking {
        createRelease(
            createReleaseRequest {
                deployment = deploymentRef {
                    namespace = "serving-a"
                    this.name = name
                }
                release = releaseSpec {
                    releaseId = "r2"
                    storageUri = storage
                    image = requestedImage
                }
                expectedUid = uid
                expectedGeneration = generation
                operationId = operation
            },
            basic("alice"),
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
            val service = ModelReleaseService(KubernetesInferenceDeployments(admitted), KubernetesTenantNamespaces(admitted))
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
        fun send() = service.create(alice, "serving-a", name, ModelRelease("r2", asked.storageUri, asked.image, ""), intent)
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
                    service.create(
                        alice, "serving-a", name,
                        ModelRelease("later", "stub://chat/later-${held.size}", "", ""), ReleaseIntent.NONE,
                    )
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
     * A single operation past the bound does not stop the release it belongs to.
     * The empty echo tells the caller that it is not remembered, and its retry is then refused as stale.
     */
    @Test
    fun anOperationTooLongToRememberIsWrittenAndItsRetryIsAborted() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        val id = "n".repeat(40_000)

        val written = create(id, uid, gen, "op-1")

        assertThat(written.current.releaseId).isEqualTo(id)
        assertThat(written.operationId).isEmpty()
        assertThat(cluster.get().metadata.annotations).doesNotContainKey(OPERATIONS_ANNOTATION)
        assertCode(statusOf { create(id, uid, gen, "op-1") }, Status.Code.ABORTED)
        assertThat(cluster.generation()).isEqualTo(gen + 1)
    }

    /**
     * Other tools' annotations share the 256 KiB the apiserver allows an object, counted in bytes of keys and values.
     * The history takes only what they leave, to the byte: where it just fits it is kept, and with one byte less room
     * the release is still written and only the history gives way.
     */
    @Test
    fun theHistoryGivesWayToOtherAnnotationsAtTheApiserversLimit() {
        cluster.deployment("plain")
        runBlocking { stub.send("r2", cluster.uid("plain"), cluster.generation("plain"), "op-1", name = "plain") }
        val room = ANNOTATION_LIMIT - annotationBytes("plain")

        for ((name, spare) in listOf("fits" to 0, "short" to 1)) {
            cluster.deployment(name)
            fill(name, room + spare)
            val uid = cluster.uid(name)
            val gen = cluster.generation(name)

            val written = runBlocking { stub.send("r2", uid, gen, "op-1", name = name) }

            assertThat(cluster.serves(name)).isEqualTo("stub://chat/r2")
            assertThat(annotationBytes(name)).describedAs(name).isLessThanOrEqualTo(ANNOTATION_LIMIT)
            val retry = runCatching { runBlocking { stub.send("r2", uid, gen, "op-1", name = name) } }
            if (spare == 0) {
                assertThat(annotationBytes(name)).isEqualTo(ANNOTATION_LIMIT)
                assertThat(written.operationId).isEqualTo("op-1")
                assertThat(retry.getOrThrow()).isEqualTo(written)
            } else {
                assertThat(written.operationId).isEmpty()
                assertCode((retry.exceptionOrNull() as StatusException).status, Status.Code.ABORTED)
            }
            assertThat(cluster.generation(name)).isEqualTo(gen + 1)
        }
    }

    /** The oldest go first, and a release without an operation ID is not refused for the history of the others. */
    @Test
    fun theOldestOperationsGiveWayFirstAndAnyReleaseIsStillWritten() {
        val uid = cluster.uid()
        val start = cluster.generation()
        for (i in 1..3) {
            create("m$i", uid, cluster.generation(), "op-$i")
            cluster.ready()
        }
        // Room for about one operation and a half beside what the next release writes for itself.
        val history = cluster.get().metadata.annotations[OPERATIONS_ANNOTATION]!!.length
        fill("chat", ANNOTATION_LIMIT - annotationBytes("chat") + history / 2)

        create("plain")
        cluster.ready()

        assertThat(cluster.serves()).isEqualTo("stub://chat/plain")
        assertThat(annotationBytes("chat")).isLessThanOrEqualTo(ANNOTATION_LIMIT)
        assertThat(create("m3", uid, start + 2, "op-3").current.releaseId).isEqualTo("m3")
        assertCode(statusOf { create("m1", uid, start, "op-1") }, Status.Code.ABORTED)

        // With no room for any of them the list goes as a whole.
        cluster.edit { it.metadata.annotations.remove("example.com/other") }
        fill("chat", ANNOTATION_LIMIT - annotationBytes("chat") + cluster.get().metadata.annotations[OPERATIONS_ANNOTATION]!!.length)
        create("last")
        assertThat(cluster.serves()).isEqualTo("stub://chat/last")
        assertThat(cluster.get().metadata.annotations).doesNotContainKey(OPERATIONS_ANNOTATION)
        assertCode(statusOf { create("m3", uid, start + 2, "op-3") }, Status.Code.ABORTED)
    }

    /** What the apiserver adds up (TotalAnnotationSizeLimitB): the UTF-8 bytes of every key and value. */
    private fun annotationBytes(name: String): Int =
        cluster.get(name).metadata.annotations.orEmpty().entries.sumOf { it.key.toByteArray().size + it.value.toByteArray().size }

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
