package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.grpc.ClusterCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcProperties
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.ReleaseReconcilerLifecycle
import io.github.lkhun9311.gpuaas.controlapi.grpc.assertCode
import io.github.lkhun9311.gpuaas.controlapi.grpc.signedIn
import io.github.lkhun9311.gpuaas.controlapi.grpc.statusOf
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.createReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import io.github.lkhun9311.gpuaas.controlapi.release.DeploymentState
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.ModelReleaseService
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseAttempt
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseIntent
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseOperation
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseReconciler
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesInferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.OPERATIONS_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.RELEASE_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal.OpenIntent
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.security.TestAccess
import io.grpc.Status
import java.time.Duration
import java.util.Optional
import java.util.UUID
import java.util.concurrent.CyclicBarrier
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.concurrent.thread
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.dao.DataAccessResourceFailureException
import org.springframework.jdbc.core.simple.JdbcClient

/**
 * What becomes of a release whose process died between its intent and its outcome, or never learnt the answer.
 *
 * A crash is the use case called without the outcome that follows it in ModelReleaseGrpcService, because a process that
 * dies there leaves exactly that behind; the kind rehearsal kills a real one.
 *
 * Mutations that turn this red: write the intent after the update; settle by the object's release instead of the
 * attempt; answer the undecidable cases as not applied; skip the age of the intent.
 */
@EnableKubernetesMockClient(crud = true)
class ReleaseReconcilerTest : PostgresTest() {

    @Autowired lateinit var production: GrpcServices

    @Autowired lateinit var journal: ReleaseJournal

    @Autowired lateinit var jdbc: JdbcClient

    lateinit var client: KubernetesClient

    private lateinit var cluster: ReleaseCluster
    private lateinit var real: InferenceDeployments
    private val name = "c-" + UUID.randomUUID().toString().take(8)
    private val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")

    private class Crash : Error("the process died here")

    @BeforeEach
    fun start() {
        cluster = ReleaseCluster(client)
        cluster.tenant()
        cluster.deployment(name)
        real = KubernetesInferenceDeployments(client)
    }

    private fun service(deployments: InferenceDeployments = real, journal: ReleaseJournal = this.journal) =
        ModelReleaseService(deployments, KubernetesTenantNamespaces(client), journal, TestAccess.byRole())

    private fun attempt(id: String) = ReleaseAttempt.create(
        alice, "serving-a", name, ModelRelease(id, "stub://chat/$id", "", ""), ReleaseIntent.NONE,
    )

    /** Writes the release and dies before the outcome. */
    private fun crashAfterTheWrite(id: String): ReleaseAttempt = attempt(id).also { service().create(it) }

    /** Dies with the intent written and nothing sent. */
    private fun crashBeforeTheWrite(id: String): ReleaseAttempt {
        val a = attempt(id)
        assertThatThrownBy { service(writing { _, _ -> throw Crash() }).create(a) }.isInstanceOf(Crash::class.java)
        return a
    }

    private fun writing(replace: (DeploymentState, () -> DeploymentState) -> DeploymentState) =
        object : InferenceDeployments by real {
            override fun write(
                read: DeploymentState,
                current: ModelRelease,
                previous: ModelRelease?,
                operation: ReleaseOperation.Key?,
                attempt: String,
                beforeUpdate: Runnable,
            ): DeploymentState = replace(read) { real.write(read, current, previous, operation, attempt, beforeUpdate) }
        }

    private fun reconciler(settleAfter: Duration = Duration.ZERO, deployments: InferenceDeployments = real) =
        ReleaseReconciler(deployments, journal, settleAfter)

    private fun outcomesOf(a: ReleaseAttempt) =
        jdbc.releaseRows(name).filter { it.action == "release.outcome" && it.text("attempt") == a.id() }

    private fun effectOf(a: ReleaseAttempt): String? = outcomesOf(a).singleOrNull()?.text("effect")

    // --- decided by the object -------------------------------------------------------------------------------------

    /** The process that wrote is gone, and so is everything it knew; the reconciler is a new one over the same log. */
    @Test
    fun aCrashAfterTheWriteIsSettledAsAppliedAndOnlyOnce() {
        val gen = cluster.generation(name)
        val a = crashAfterTheWrite("r2")
        assertThat(outcomesOf(a)).isEmpty()

        reconciler().reconcile()
        reconciler().reconcile()

        val settled = outcomesOf(a).single()
        assertThat(settled.text("effect")).isEqualTo("APPLIED")
        assertThat(settled.text("settledBy")).isEqualTo("reconciler")
        assertThat(settled.text("evidence")).contains("carries this attempt")
        // No answer was recorded, and the record says so instead of inventing an OK.
        assertThat(settled.text("code")).isNull()
        assertThat(settled.actor).isEqualTo("alice")
        assertThat(settled.role).isEqualTo("TENANT_ADMIN")
        assertThat(settled.tenant).isEqualTo("team-a")
        assertThat(settled.text("uid")).isEqualTo(cluster.uid(name))
        assertThat(settled.detail["from"]["storageUri"].asText()).isEqualTo("stub://chat/r1")
        assertThat(settled.detail["to"]["storageUri"].asText()).isEqualTo("stub://chat/r2")
        // The object shows what the next generation holds and not who made it, so it is recorded as seen and no more.
        assertThat(settled.text("seenAtGeneration")).isEqualTo("${gen + 1}")
        assertThat(settled.detail["to"]["generation"].asLong()).isZero()
    }

    /** A later release overwrites what serves, so only the attempt on the object says that the first one landed. */
    @Test
    fun aCrashedWriteFollowedByAnotherReleaseIsStillSettledAsApplied() {
        val gen = cluster.generation(name)
        val a = crashAfterTheWrite("r2")
        cluster.ready(name)
        crashAfterTheWrite("r3")

        reconciler().reconcile()

        assertThat(effectOf(a)).isEqualTo("APPLIED")
        assertThat(outcomesOf(a).single().text("seenAtGeneration")).isEqualTo("${gen + 1}")
    }

    /** The controller's status writes move the resourceVersion and not the generation, which is what is compared. */
    @Test
    fun aCrashBeforeTheWriteIsSettledAsNotApplied() {
        val a = crashBeforeTheWrite("r2")
        cluster.ready(name)

        reconciler().reconcile()

        assertThat(effectOf(a)).isEqualTo("NOT_APPLIED")
        assertThat(outcomesOf(a).single().detail["to"]["generation"].asLong()).isZero()
        assertThat(cluster.serves(name)).isEqualTo("stub://chat/r1")
    }

    /**
     * The next caller released the very same model, so what serves now is what the dead call meant to write.
     * It still did not write it: the generation it could have made belongs to another attempt.
     */
    @Test
    fun aCrashBeforeTheWriteIsNotCreditedWithAnothersEqualRelease() {
        val a = crashBeforeTheWrite("r2")
        val b = crashAfterTheWrite("r2")

        reconciler().reconcile()

        assertThat(effectOf(a)).isEqualTo("NOT_APPLIED")
        assertThat(outcomesOf(a).single().text("evidence")).contains(b.id())
        assertThat(effectOf(b)).isEqualTo("APPLIED")
    }

    /** The release landed and an edit hid its generation, which is a different thing from not knowing whether it landed. */
    @Test
    fun aCrashedWriteFollowedByAnEditIsAppliedAtAnUnknownGeneration() {
        val a = crashAfterTheWrite("r2")
        cluster.editSpec(name) { it["replicas"] = 3 }

        reconciler().reconcile()

        assertThat(effectOf(a)).isEqualTo("APPLIED")
        assertThat(outcomesOf(a).single().text("seenAtGeneration")).isNull()
        assertThat(outcomesOf(a).single().text("evidence")).contains("hides its generation")
        // Admission may have changed what was asked for, so what was asked for is not presented as what was applied.
        assertThat(outcomesOf(a).single().detail["to"].isNull).isTrue()
        assertThat(outcomesOf(a).single().detail["requested"]["releaseId"].asText()).isEqualTo("r2")
    }

    /**
     * Usage ingestion and the key snapshot run on Spring's one scheduling thread.
     * A pass that waits for a slow apiserver must not be on it, and one that fails must not be the last.
     */
    @Test
    fun theReconcilerRunsOnAThreadOfItsOwnAndSurvivesAFailedPass() {
        val passes = LinkedBlockingQueue<String>()
        val failing = object : ReleaseJournal by journal {
            override fun open(olderThan: Duration, afterId: Long, limit: Int): List<OpenIntent> {
                passes += Thread.currentThread().name
                throw DataAccessResourceFailureException("no database")
            }
        }
        val runner = ReleaseReconcilerLifecycle(ReleaseReconciler(real, failing, Duration.ZERO), Duration.ofMillis(10))
        runner.start()
        try {
            repeat(3) { assertThat(passes.poll(10, TimeUnit.SECONDS)).isEqualTo("release-reconciler") }
        } finally {
            runner.stop()
        }
        assertThat(runner.isRunning).isFalse()
        assertThat(ReleaseReconciler::class.java.declaredMethods.flatMap { it.annotations.toList() }).isEmpty()
    }

    /**
     * Admission put the spec back, and the object had no room for the entry of a write without an operation ID.
     * The write was accepted, and the generation looks as it would had it been refused.
     * An identical one before it leaves the very same record, so that record does not tell them apart either.
     */
    @Test
    fun anAcceptedWriteThatLeftNoEntryIsNotCalledRefused() {
        val putBack = writing { read, _ ->
            real.write(read, read.spec.named("r2"), read.serving(), null, "", {})
        }
        for (before in listOf(0, 1)) {
            cluster.edit(name) {
                it.metadata.annotations = mutableMapOf("example.com/other" to "x".repeat(256 * 1024 - 2_000))
            }
            repeat(before) { service(putBack).create(attempt("r2").also { a -> journal.complete(a, "UNAVAILABLE") }) }
            val a = attempt("r2").also { service(putBack).create(it) }
            assertThat(cluster.get(name).metadata.annotations).doesNotContainKey(OPERATIONS_ANNOTATION)

            reconciler().reconcile()

            assertThat(effectOf(a)).describedAs("$before before it").isEqualTo("UNDECIDABLE")
        }
    }

    /** The entry found no room and the release record did, and that names the attempt as well. */
    @Test
    fun anAttemptTheReleaseRecordNamesIsAppliedWithoutAnEntry() {
        // The same write on another object shows what the release record and its rollback target take.
        cluster.deployment("$name-probe")
        service().create(ReleaseAttempt.create(alice, "serving-a", "$name-probe", attempt("r2").requested(), ReleaseIntent.NONE))
        val records = (cluster.get("$name-probe").metadata.annotations - OPERATIONS_ANNOTATION).entries.sumOf { it.key.length + it.value.length }
        val key = "example.com/other"
        cluster.edit(name) { it.metadata.annotations = mutableMapOf(key to "x".repeat(240 * 1024 - records - key.length)) }
        val a = crashAfterTheWrite("r2")
        val annotations = cluster.get(name).metadata.annotations
        assertThat(annotations).doesNotContainKey(OPERATIONS_ANNOTATION)
        assertThat(annotations[RELEASE_ANNOTATION]).contains(a.id())

        reconciler().reconcile()

        assertThat(effectOf(a)).isEqualTo("APPLIED")
    }

    /**
     * An accepted write that changed nothing left no entry, and the next call made the next generation from the same one.
     * That call read what the first had written, so it does not show that the first was never written.
     */
    @Test
    fun aWriteFromTheSameGenerationSpeaksOnlyForWhatItRead() {
        cluster.edit(name) { it.metadata.annotations = mutableMapOf("example.com/other" to "x".repeat(256 * 1024 - 2_000)) }
        val a = attempt("r2").also { service(writing { read, _ -> real.write(read, read.spec.named("r2"), read.serving(), null, "", {}) }).create(it) }
        cluster.edit(name) { it.metadata.annotations.remove("example.com/other") }
        val b = crashAfterTheWrite("r3")

        reconciler().reconcile()

        assertThat(effectOf(a)).isEqualTo("UNDECIDABLE")
        assertThat(effectOf(b)).isEqualTo("APPLIED")
    }

    // --- not decidable -----------------------------------------------------------------------------------------------

    /** The same object is left by an edit after a call that wrote nothing, and by an edit that erased the evidence. */
    @Test
    fun anOutsideWriteThatHidesWhoMadeTheGenerationIsUndecidable() {
        val a = crashBeforeTheWrite("r2")
        cluster.editSpec(name) { it["image"] = "engine:edited" }

        reconciler().reconcile()

        assertThat(effectOf(a)).isEqualTo("UNDECIDABLE")
        assertThat(outcomesOf(a).single().text("evidence")).contains("nothing on it says who wrote generation")

        val b = crashAfterTheWriteOf("r3")
        cluster.edit(name) { it.metadata.annotations = mutableMapOf() }
        reconciler().reconcile()

        assertThat(effectOf(b)).isEqualTo("UNDECIDABLE")
    }

    /**
     * The dead call made generation N+1 and its evidence was removed; the next release was decided on N+1, and admission
     * turned it into no change.
     * That release stands at N+1 without having made it, so it is no evidence that the dead call did not.
     */
    @Test
    fun aReleaseDecidedOnTheNextGenerationDoesNotSpeakAgainstTheOneThatMadeIt() {
        val gen = cluster.generation(name)
        val a = crashAfterTheWrite("r2")
        cluster.edit(name) { it.metadata.annotations = mutableMapOf() }
        crashAfterTheWriteOf("r3")
        // The entry as such a release leaves it; the mock apiserver runs no admission.
        cluster.edit(name) {
            val held = it.metadata.annotations[OPERATIONS_ANNOTATION]!!
            it.metadata.annotations[OPERATIONS_ANNOTATION] = held.replace("\"sent\":", "\"generation\":${gen + 1},\"sent\":")
        }

        reconciler().reconcile()

        assertThat(effectOf(a)).isEqualTo("UNDECIDABLE")
    }

    private fun crashAfterTheWriteOf(id: String): ReleaseAttempt {
        cluster.ready(name)
        return crashAfterTheWrite(id)
    }

    @Test
    fun aDeletedOrRecreatedObjectIsUndecidable() {
        val a = crashAfterTheWrite("r2")
        cluster.delete(name)
        reconciler().reconcile()
        assertThat(effectOf(a)).isEqualTo("UNDECIDABLE")
        assertThat(outcomesOf(a).single().text("evidence")).contains("gone")

        cluster.deployment(name)
        val b = crashAfterTheWrite("r2")
        cluster.delete(name)
        // The successor is at the generation the write was decided on, which would read as "never written".
        cluster.deployment(name)
        reconciler().reconcile()
        assertThat(effectOf(b)).isEqualTo("UNDECIDABLE")
        assertThat(outcomesOf(b).single().text("evidence")).contains("created again")
    }

    // --- not yet --------------------------------------------------------------------------------------------------------

    @Test
    fun anIntentWhoseWriteMayStillLandIsLeftOpen() {
        val a = crashBeforeTheWrite("r2")

        reconciler(Duration.ofHours(1)).reconcile()

        assertThat(outcomesOf(a)).isEmpty()
    }

    @Test
    fun anUnreachableClusterDecidesNothing() {
        val a = crashAfterTheWrite("r2")
        val down = object : InferenceDeployments by real {
            override fun find(namespace: String, name: String): Optional<DeploymentState> =
                throw ClusterUnavailableException("the Kubernetes API is unavailable", null)
        }

        reconciler(deployments = down).reconcile()
        assertThat(outcomesOf(a)).isEmpty()

        reconciler().reconcile()
        assertThat(effectOf(a)).isEqualTo("APPLIED")
    }

    /** One intent that cannot be read must not leave every later one open. */
    @Test
    fun anIntentThatFailsDoesNotHoldBackTheNext() {
        val a = crashAfterTheWrite("r2")
        cluster.ready(name)
        val b = crashAfterTheWrite("r3")
        val failed = AtomicBoolean()
        val once = object : InferenceDeployments by real {
            override fun find(namespace: String, name: String): Optional<DeploymentState> {
                if (name == this@ReleaseReconcilerTest.name && failed.compareAndSet(false, true)) {
                    throw IllegalStateException("cannot be read")
                }
                return real.find(namespace, name)
            }
        }

        reconciler(deployments = once).reconcile()

        assertThat(outcomesOf(a)).isEmpty()
        assertThat(effectOf(b)).isEqualTo("APPLIED")
    }

    // --- races --------------------------------------------------------------------------------------------------------

    /** Both replicas find the intent open and read the object before either writes the outcome. */
    @Test
    fun twoReplicasReconcilingAtOnceLeaveOneRecord() {
        val a = crashAfterTheWrite("r2")
        val both = CyclicBarrier(2)
        val together = object : InferenceDeployments by real {
            override fun find(namespace: String, name: String): Optional<DeploymentState> {
                val state = real.find(namespace, name)
                if (name == this@ReleaseReconcilerTest.name) {
                    both.await(10, TimeUnit.SECONDS)
                }
                return state
            }
        }

        val replicas = List(2) { thread { reconciler(deployments = together).reconcile() } }
        replicas.forEach { it.join(20_000) }

        assertThat(outcomesOf(a)).hasSize(1)
        assertThat(effectOf(a)).isEqualTo("APPLIED")
    }

    /** A call that was only slow finds its attempt settled, and neither fails nor adds a second record. */
    @Test
    fun anOutcomeWrittenAfterTheReconcilersIsDropped() {
        val a = crashAfterTheWrite("r2")
        reconciler().reconcile()

        journal.complete(a, "OK")

        assertThat(outcomesOf(a).single().text("settledBy")).isEqualTo("reconciler")
    }

    // --- through the RPC ----------------------------------------------------------------------------------------------

    private fun createOver(deployments: InferenceDeployments, journal: ReleaseJournal = this.journal): Status {
        val service = ModelReleaseGrpcService(
            service(deployments, journal), EveryReplicaServes, journal, ClusterCalls(Duration.ofSeconds(5)), Duration.ofSeconds(20), Duration.ofMillis(20), Duration.ofMillis(20),
        )
        InProcessGrpc(GrpcServices(listOf(service), production.auth)).use { server ->
            return statusOf {
                runBlocking {
                    ModelReleaseServiceCoroutineStub(server.channel).createRelease(
                        createReleaseRequest {
                            deployment = deploymentRef {
                                namespace = "serving-a"
                                this.name = this@ReleaseReconcilerTest.name
                            }
                            release = releaseSpec {
                                releaseId = "r2"
                                storageUri = "stub://chat/r2"
                            }
                        },
                        signedIn("alice"),
                    )
                }
            }
        }
    }

    /**
     * The update landed and its answer did not, so the caller was told UNAVAILABLE about a release that is serving.
     * The log must not call that a refusal, and must keep what the caller was told.
     */
    @Test
    fun aWriteWhoseAnswerWasLostIsSettledFromTheObjectWithTheCodeTheCallerGot() {
        val lost = writing { _, write ->
            write()
            throw ClusterUnavailableException("the Kubernetes API is unavailable", null)
        }

        assertCode(createOver(lost), Status.Code.UNAVAILABLE)
        assertThat(jdbc.releaseRows(name).map { it.action }).containsExactly("release.intent", "release.unsettled")

        reconciler().reconcile()

        val settled = jdbc.releaseRows(name).single { it.action == "release.outcome" }
        assertThat(settled.text("effect")).isEqualTo("APPLIED")
        assertThat(settled.text("code")).isEqualTo("UNAVAILABLE")
    }

    /** The log is read from inside the update, on its own connection, so only a committed intent is seen. */
    @Test
    fun theIntentIsDurableBeforeTheUpdateIsSent() {
        var seen: List<String>? = null
        val a = attempt("r2")
        service(
            writing { _, write ->
                seen = jdbc.releaseRows(name).map { "${it.action} ${it.text("attempt")}" }
                write()
            },
        ).create(a)

        assertThat(seen).containsExactly("release.intent ${a.id()}")
    }

    @Test
    fun aReleaseWhoseIntentCannotBeRecordedIsNotWritten() {
        val down = object : ReleaseJournal by journal {
            override fun intend(attempt: ReleaseAttempt) = throw DataAccessResourceFailureException("no database")
        }

        assertCode(createOver(real, down), Status.Code.UNAVAILABLE)

        assertThat(cluster.serves(name)).isEqualTo("stub://chat/r1")
        assertThat(jdbc.releaseRows(name).single().text("effect")).isEqualTo("NOT_APPLIED")
    }

    /** The age must cover the longest call and the apiserver's own limit, or a live write could be settled as absent. */
    @Test
    fun aSettleAgeShorterThanAWriteCanTakeIsRefusedAtStartup() {
        val tooShort = GrpcProperties(maxCallDuration = Duration.ofSeconds(90))
        assertThat(tooShort.releasesEnabled).describedAs("no reconciler runs, so the default age fits any call").isFalse()
        assertThatThrownBy {
            GrpcProperties(releasesEnabled = true, maxCallDuration = Duration.ofSeconds(10), releaseSettleAfter = Duration.ofSeconds(69))
        }
            .isInstanceOf(IllegalArgumentException::class.java)
            .hasMessageContaining("release-settle-after")
        GrpcProperties(releasesEnabled = true, maxCallDuration = Duration.ofSeconds(10), releaseSettleAfter = Duration.ofSeconds(70))
    }
}
