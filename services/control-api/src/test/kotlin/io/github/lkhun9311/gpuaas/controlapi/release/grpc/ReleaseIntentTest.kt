package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientBuilder
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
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
import io.github.lkhun9311.gpuaas.controlapi.release.DeploymentState
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.ModelReleaseService
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseOperation
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesInferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.OPERATIONS_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments
import io.grpc.Status
import io.grpc.StatusException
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

/** The apiserver's own limit on one object's annotations. */
private const val ANNOTATION_LIMIT = 256 * 1024

/**
 * The caller's intent across calls: the release a write was decided on, and the operation ID that ties a retry to its
 * first attempt.
 *
 * Mutations that turn this red: skip the expected-release check in ModelReleaseService.create or rollback; skip the
 * lookup of the operation before the write, or after a conflict; leave the operation out of the object's update.
 */
@EnableKubernetesMockClient(crud = true)
class ReleaseIntentTest : PostgresTest() {

    @Autowired lateinit var production: GrpcServices

    lateinit var client: KubernetesClient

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
    private fun replica(wrap: (InferenceDeployments) -> InferenceDeployments = { it }): ModelReleaseServiceCoroutineStub {
        val own = KubernetesClientBuilder().withConfig(client.configuration).build()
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
        val stubs = listOf(replica(together), replica(together))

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

        assertCode(statusOf { create("m0", uid, start, "op-0") }, Status.Code.ABORTED)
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
        create("own")
        cluster.edit { it.metadata.annotations[OPERATIONS_ANNOTATION] = operations }

        assertCode(statusOf { create("r2", uid, gen, "op-1") }, Status.Code.ABORTED)
        assertThat(cluster.serves()).isEqualTo("stub://chat/own")
    }

    /**
     * A mutating admission webhook changes the image on its way in, such as one that pins a tag to a digest.
     * Both answers name the operation as it was sent, so a caller comparing them does not see two releases.
     */
    @Test
    fun aRetryAnswersAsTheFirstCallDidWhenAdmissionRewroteTheRelease() {
        val uid = cluster.uid()
        val gen = cluster.generation()
        val rewriting = replica { real ->
            object : InferenceDeployments by real {
                override fun write(
                    read: DeploymentState,
                    current: ModelRelease,
                    previous: ModelRelease?,
                    operation: ReleaseOperation.Key?,
                    beforeUpdate: Runnable,
                ): DeploymentState {
                    val w = real.write(read, current, previous, operation, beforeUpdate)
                    // The mock apiserver runs no webhook, so its answer is changed here to the one an admitted write gets.
                    return DeploymentState(
                        w.namespace, w.name, w.version, ModelRelease("", w.spec.storageUri, "engine@sha256:pinned", ""),
                        w.recorded, w.previous, w.hasEngine, w.trackedBy, w.fixedZero, w.modelName, w.recordedModelName,
                        w.runtime, w.recordedRuntime, w.recordedGeneration, w.operations, w.deleting, w.status,
                    )
                }
            }
        }
        val first = create("r2", uid, gen, "op-1", on = rewriting)

        assertThat(first.current.releaseId).isEqualTo("r2")
        assertThat(create("r2", uid, gen, "op-1")).isEqualTo(first)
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
            cluster.edit(name) {
                val a = it.metadata.annotations
                val edited = edit(a[OPERATIONS_ANNOTATION]!!)
                assertThat(edited).describedAs(name).isNotEqualTo(a[OPERATIONS_ANNOTATION])
                a[OPERATIONS_ANNOTATION] = edited
            }

            assertCode(statusOf { runBlocking { stub.send("r2", uid, gen, "op-1", name = name) } }, Status.Code.ABORTED)
            assertThat(cluster.generation(name)).isEqualTo(gen + 1)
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
