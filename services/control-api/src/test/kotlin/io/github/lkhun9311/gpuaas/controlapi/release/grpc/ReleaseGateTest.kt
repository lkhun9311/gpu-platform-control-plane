package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.CreateReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineImplBase
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RollbackReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutState
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamRolloutRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.servedReplica
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.servedRevision
import io.grpc.Metadata
import io.grpc.Status
import io.grpc.StatusException
import io.grpc.inprocess.InProcessChannelBuilder
import io.grpc.inprocess.InProcessServerBuilder
import java.io.File
import java.net.ServerSocket
import java.time.Duration
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.io.TempDir

private const val UID = "u-1"
private const val R1 = "stub://chat/r1"
private const val R2 = "stub://chat/r2"
private const val BASE = 1L
private const val CANDIDATE = 2L
private const val RESTORED = 3L

/**
 * The gate's exit code for every way a release can go, against a server scripted for one case at a time.
 * The server's defaults are a release that passes: r1 served at generation 1, r2 written as generation 2, and a
 * rollback that writes r1 as generation 3.
 */
class ReleaseGateTest {

    /** One status of [generation], with two replicas that say they serve [uri]. */
    private fun status(
        generation: Long,
        state: RolloutState,
        uri: String,
        uid: String = UID,
        now: Long = generation,
        engine: String = "engine:v1",
    ) =
        rolloutStatus {
            targetGeneration = generation
            this.generation = now
            this.uid = uid
            this.state = state
            served = servedRevision {
                for (pod in listOf("a", "b")) {
                    replicas += servedReplica {
                        this.pod = pod
                        matches = state == RolloutState.ROLLOUT_STATE_READY
                        storageUri = uri
                        image = engine
                    }
                }
            }
        }

    private fun ready(generation: Long, uri: String) = status(generation, RolloutState.ROLLOUT_STATE_READY, uri)

    private fun refuse(code: Status.Code): Nothing = throw StatusException(code.toStatus().withDescription("scripted"))

    /** Sends [messages] and then stays open, as the service does while nothing changes. */
    private fun open(vararg messages: RolloutStatus): Flow<RolloutStatus> = flow {
        messages.forEach { emit(it) }
        awaitCancellation()
    }

    /** Sends [messages] and ends, as the service does after a final state. */
    private fun ended(vararg messages: RolloutStatus): Flow<RolloutStatus> = flow { messages.forEach { emit(it) } }

    private inner class Scripted : ModelReleaseServiceCoroutineImplBase() {
        val creates = CopyOnWriteArrayList<CreateReleaseRequest>()
        val rollbacks = CopyOnWriteArrayList<RollbackReleaseRequest>()
        val streams = CopyOnWriteArrayList<StreamRolloutRequest>()

        /** Each is given how many calls of its kind came before this one. */
        var onCreate: suspend (Int) -> Release = {
            release {
                generation = CANDIDATE
                uid = UID
                current = releaseSpec { storageUri = R2 }
                previous = releaseSpec { storageUri = R1 }
            }
        }
        var onRollback: suspend (Int) -> Release = {
            release {
                generation = RESTORED
                uid = UID
                current = releaseSpec { storageUri = R1 }
            }
        }
        var baseline: (Int) -> Flow<RolloutStatus> = { ended(ready(BASE, R1)) }
        var candidate: (Int) -> Flow<RolloutStatus> = { ended(ready(CANDIDATE, R2)) }
        var restored: (Int) -> Flow<RolloutStatus> = { ended(ready(RESTORED, R1)) }

        override suspend fun createRelease(request: CreateReleaseRequest): Release {
            creates += request
            return onCreate(creates.size - 1)
        }

        override suspend fun rollbackRelease(request: RollbackReleaseRequest): Release {
            rollbacks += request
            return onRollback(rollbacks.size - 1)
        }

        override fun streamRollout(request: StreamRolloutRequest): Flow<RolloutStatus> {
            val before = streams.count { it.generation == request.generation }
            streams += request
            return when (request.generation) {
                0L -> baseline(before)
                CANDIDATE -> candidate(before)
                RESTORED -> restored(before)
                else -> error("no script for generation ${request.generation}")
            }
        }
    }

    private val server = Scripted()
    private val cancel = CompletableDeferred<Unit>()

    /** Given each line the gate prints, at the moment it prints it. */
    private var onLine: (String) -> Unit = {}

    /** Short enough that a case which waits for a budget takes about a second. */
    private val budgets = GateBudgets(
        baseline = Duration.ofMillis(600),
        candidate = Duration.ofMillis(600),
        restore = Duration.ofMillis(600),
        call = Duration.ofMillis(300),
        backoff = Duration.ofMillis(20),
        cancelRollback = Duration.ofMillis(300),
    )

    private fun gate(): GateOutcome {
        val name = InProcessServerBuilder.generateName()
        val grpc = InProcessServerBuilder.forName(name).addService(server).build().start()
        val channel = InProcessChannelBuilder.forName(name).build()
        try {
            // The outer bound turns a gate that waits for ever into a failed test rather than a hung build.
            return runBlocking {
                withTimeout(20_000) {
                    runGate(
                        ModelReleaseServiceCoroutineStub(channel), Metadata(),
                        GateRequest("serving-a", "chat", "r2", R2, run = "run-7"), "tenant-key", budgets, cancel,
                    ) { onLine(it) }
                }
            }
        } finally {
            channel.shutdownNow()
            grpc.shutdownNow()
        }
    }

    private fun assertExit(outcome: GateOutcome, code: Int) =
        assertThat(outcome.code).describedAs(outcome.summary).isEqualTo(code)

    @Test
    fun aCandidateEveryReplicaServesPasses() {
        assertExit(gate(), EXIT_SERVED)
        assertThat(server.rollbacks).isEmpty()
        // The create is guarded by the baseline it was decided on, and named so a retry writes nothing twice.
        val create = server.creates.single()
        assertThat(create.expectedUid).isEqualTo(UID)
        assertThat(create.expectedGeneration).isEqualTo(BASE)
        assertThat(create.operationId).isEqualTo("run-7-create")
        // The follow names the write's own UID and generation, and carries the key without which nothing is READY.
        val follow = server.streams.single { it.generation == CANDIDATE }
        assertThat(follow.uid).isEqualTo(UID)
        assertThat(follow.tenantApiKey).isEqualTo("tenant-key")
    }

    /** The issue's own mutation: a failure that was restored must still fail the job. */
    @Test
    fun aFailedCandidateIsRestoredAndStillFailsTheJob() {
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2)) }
        assertExit(gate(), EXIT_FAILED_RESTORED)
        val rollback = server.rollbacks.single()
        assertThat(rollback.uid).isEqualTo(UID)
        assertThat(rollback.generation).isEqualTo(CANDIDATE)
        assertThat(rollback.operationId).isEqualTo("run-7-rollback")
    }

    @Test
    fun aReplicaThatStillServesSomethingElseAtTheBudgetFailsTheCandidate() {
        server.candidate = { open(status(CANDIDATE, RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, R1)) }
        assertExit(gate(), EXIT_FAILED_RESTORED)
    }

    @Test
    fun aCandidateNothingCouldVerifyIsUnknownAndNeverFailedOrPassed() {
        server.candidate = { open(status(CANDIDATE, RolloutState.ROLLOUT_STATE_UNVERIFIED, R2)) }
        assertExit(gate(), EXIT_UNKNOWN_RESTORED)
        assertThat(server.rollbacks).hasSize(1)
    }

    @Test
    fun aStreamThatEndsUnverifiedIsUnknownAtOnce() {
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_UNVERIFIED, R2)) }
        assertExit(gate(), EXIT_UNKNOWN_RESTORED)
        // The service ends the stream when no later check can succeed, so opening it again would only spend the budget.
        assertThat(server.streams.count { it.generation == CANDIDATE }).isEqualTo(1)
    }

    @Test
    fun aCutStreamIsOpenedAgainForTheSameRelease() {
        server.candidate = { n ->
            when (n) {
                0 -> flow {
                    emit(status(CANDIDATE, RolloutState.ROLLOUT_STATE_PROGRESSING, R2))
                    refuse(Status.Code.UNAVAILABLE)
                }
                1 -> ended()
                else -> ended(ready(CANDIDATE, R2))
            }
        }
        assertExit(gate(), EXIT_SERVED)
        val follows = server.streams.filter { it.generation == CANDIDATE }
        assertThat(follows).hasSize(3)
        assertThat(follows.map { it.uid }.distinct()).containsExactly(UID)
        assertThat(server.rollbacks).isEmpty()
    }

    /** What was seen before an outage says nothing about the end, so it must not be reported as a failure. */
    @Test
    fun aStateSeenBeforeAnOutageIsNotTheVerdict() {
        server.candidate = { n ->
            flow {
                if (n == 0) emit(status(CANDIDATE, RolloutState.ROLLOUT_STATE_PROGRESSING, R2))
                refuse(Status.Code.UNAVAILABLE)
            }
        }
        assertExit(gate(), EXIT_UNKNOWN_RESTORED)
    }

    @Test
    fun aCreateWhoseAnswerWasLostIsSentAgainUnderTheSameOperation() {
        val first = server.onCreate
        server.onCreate = { n -> if (n == 0) refuse(Status.Code.UNAVAILABLE) else first(n) }
        assertExit(gate(), EXIT_SERVED)
        assertThat(server.creates).hasSize(2)
        // The service returns the first result only to the same request, so nothing in it may differ.
        assertThat(server.creates[1]).isEqualTo(server.creates[0])
        assertThat(server.creates[0].operationId).isEqualTo("run-7-create")
    }

    /** The first attempt may have landed, so a later refusal does not show that nothing was written. */
    @Test
    fun aCreateThatMayHaveLandedAndIsThenRefusedIsNotReportedAsUnwritten() {
        server.onCreate = { n -> refuse(if (n == 0) Status.Code.UNAVAILABLE else Status.Code.PERMISSION_DENIED) }
        assertExit(gate(), EXIT_NOT_RESTORED)
        assertThat(server.rollbacks).isEmpty()
    }

    @Test
    fun aCreateRefusedOutrightWroteNothing() {
        server.onCreate = { refuse(Status.Code.FAILED_PRECONDITION) }
        assertExit(gate(), EXIT_NOT_WRITTEN)
        assertThat(server.creates).hasSize(1)
        assertThat(server.rollbacks).isEmpty()
    }

    /** A status update between the service's read and its write also ends ABORTED, so one such answer proves nothing. */
    @Test
    fun aCreateAbortedEveryTimeIsSuperseded() {
        server.onCreate = { refuse(Status.Code.ABORTED) }
        assertExit(gate(), EXIT_SUPERSEDED)
        assertThat(server.creates).hasSize(3)
        assertThat(server.rollbacks).isEmpty()
    }

    @Test
    fun aReleaseSomeoneElseMadeMeanwhileIsNeverRolledBack() {
        server.candidate = { flow { refuse(Status.Code.ABORTED) } }
        assertExit(gate(), EXIT_SUPERSEDED)
        assertThat(server.rollbacks).isEmpty()
    }

    @Test
    fun aMessageOfANewerGenerationIsSupersededAndNotRolledBack() {
        server.candidate = { open(status(CANDIDATE, RolloutState.ROLLOUT_STATE_PROGRESSING, R2, now = CANDIDATE + 1)) }
        assertExit(gate(), EXIT_SUPERSEDED)
        assertThat(server.rollbacks).isEmpty()
    }

    @Test
    fun aRollbackTheObjectHasMovedPastIsSuperseded() {
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2)) }
        server.onRollback = { refuse(Status.Code.ABORTED) }
        assertExit(gate(), EXIT_SUPERSEDED)
        assertThat(server.rollbacks).hasSize(3)
        assertThat(server.rollbacks.map { it.generation }.distinct()).containsExactly(CANDIDATE)
    }

    @Test
    fun aRollbackAbortedOnceIsSentAgain() {
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2)) }
        val first = server.onRollback
        server.onRollback = { n -> if (n == 0) refuse(Status.Code.ABORTED) else first(n) }
        assertExit(gate(), EXIT_FAILED_RESTORED)
    }

    @Test
    fun aRefusedRollbackIsNotARestore() {
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2)) }
        server.onRollback = { refuse(Status.Code.FAILED_PRECONDITION) }
        assertExit(gate(), EXIT_NOT_RESTORED)
    }

    @Test
    fun aRestoreThatIsNotServedInItsBudgetIsNotARestore() {
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2)) }
        server.restored = { open(status(RESTORED, RolloutState.ROLLOUT_STATE_PROGRESSING, R1)) }
        assertExit(gate(), EXIT_NOT_RESTORED)
    }

    /** The rollback target is read from an annotation, so READY alone does not show that the baseline came back. */
    @Test
    fun aRestoreToSomethingTheBaselineDidNotServeIsNotARestore() {
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2)) }
        server.restored = { ended(ready(RESTORED, "stub://chat/r9")) }
        assertExit(gate(), EXIT_NOT_RESTORED)
    }

    @Test
    fun aReadyOfAnotherGenerationOrObjectDoesNotPass() {
        server.candidate = {
            ended(
                ready(BASE, R2),
                status(CANDIDATE, RolloutState.ROLLOUT_STATE_READY, R2, uid = "u-2"),
                status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2),
            )
        }
        assertExit(gate(), EXIT_FAILED_RESTORED)
    }

    @Test
    fun aBaselineThatCannotBeVerifiedWritesNothing() {
        server.baseline = { ended(status(BASE, RolloutState.ROLLOUT_STATE_UNVERIFIED, R1)) }
        assertExit(gate(), EXIT_NOT_WRITTEN)
        assertThat(server.creates).isEmpty()
    }

    /** The service gives this code for a recreated object, one scaled to zero and one being deleted alike. */
    @Test
    fun aStreamRefusedAsFailedPreconditionIsUnknown() {
        server.candidate = { flow { refuse(Status.Code.FAILED_PRECONDITION) } }
        assertExit(gate(), EXIT_UNKNOWN_RESTORED)
    }

    @Test
    fun aCreateThatAnswersAnotherAddressFailsTheCandidate() {
        server.onCreate = {
            release {
                generation = CANDIDATE
                uid = UID
                current = releaseSpec { storageUri = "stub://chat/pinned" }
                previous = releaseSpec { storageUri = R1 }
            }
        }
        // The stream would say READY, for whatever the object now holds.
        assertExit(gate(), EXIT_FAILED_RESTORED)
    }

    @Test
    fun cancelledBeforeTheCreateSendsNothing() {
        server.baseline = {
            flow {
                cancel.complete(Unit)
                awaitCancellation()
            }
        }
        assertExit(gate(), EXIT_CANCELLED)
        assertThat(server.creates).isEmpty()
        assertThat(server.rollbacks).isEmpty()
    }

    /** No generation is known yet, so a rollback could not name the release it reverts. */
    @Test
    fun cancelledWhileTheCreateIsUnansweredSendsNoRollback() {
        server.onCreate = {
            cancel.complete(Unit)
            awaitCancellation()
        }
        val outcome = gate()
        assertExit(outcome, EXIT_CANCELLED)
        assertThat(server.rollbacks).isEmpty()
        assertThat(outcome.summary).contains("may be written")
    }

    @Test
    fun cancelledWhileFollowingSendsOneGuardedRollback() {
        server.candidate = {
            flow {
                cancel.complete(Unit)
                awaitCancellation()
            }
        }
        assertExit(gate(), EXIT_CANCELLED)
        val rollback = server.rollbacks.single()
        assertThat(rollback.uid).isEqualTo(UID)
        assertThat(rollback.generation).isEqualTo(CANDIDATE)
        // It is sent and not followed.
        assertThat(server.streams.none { it.generation == RESTORED }).isTrue()
    }

    @Test
    fun cancelledDuringTheRestoreSendsNothingMore() {
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2)) }
        server.restored = {
            flow {
                cancel.complete(Unit)
                awaitCancellation()
            }
        }
        assertExit(gate(), EXIT_CANCELLED)
        assertThat(server.rollbacks).hasSize(1)
    }

    /** The numbers are what a pipeline reads, so a constant that changed would change them unseen by every other case. */
    @Test
    fun theExitCodesAreTheDocumentedNumbers() {
        assertThat(
            listOf(
                EXIT_SERVED, EXIT_NOT_WRITTEN, EXIT_FAILED_RESTORED, EXIT_SUPERSEDED, EXIT_NOT_RESTORED,
                EXIT_UNKNOWN_RESTORED, EXIT_CANCELLED,
            ),
        ).containsExactly(0, 3, 10, 11, 12, 13, 14)
    }

    /**
     * Admission turned the release back into what was served, and the service then answers the generation from before.
     * A rollback of that generation would revert the release that was there before the job started.
     */
    @Test
    fun aCreateThatWroteNothingIsNeverRolledBack() {
        server.onCreate = {
            release {
                generation = BASE
                uid = UID
                current = releaseSpec { storageUri = R1 }
                previous = releaseSpec { storageUri = "stub://chat/r0" }
            }
        }
        assertExit(gate(), EXIT_NOT_WRITTEN)
        assertThat(server.rollbacks).isEmpty()
    }

    /** The cancellation arrives after the baseline and before the create, where nothing waits for it. */
    @Test
    fun cancelledAsTheCreateIsAboutToBeSentSendsNothing() {
        onLine = { if (it.contains("\"step\":\"create\"")) cancel.complete(Unit) }
        val outcome = gate()
        assertExit(outcome, EXIT_CANCELLED)
        assertThat(server.creates).isEmpty()
        assertThat(outcome.summary).contains("nothing was sent")
    }

    /** The end of the budget is judged by a read made then, and that read can also find the candidate served. */
    @Test
    fun aCandidateServedAtTheLastReadPasses() {
        server.candidate = { n ->
            if (n == 0) open(status(CANDIDATE, RolloutState.ROLLOUT_STATE_PROGRESSING, R2)) else ended(ready(CANDIDATE, R2))
        }
        assertExit(gate(), EXIT_SERVED)
        assertThat(server.rollbacks).isEmpty()
    }

    /** The mismatch was seen on a stream that stayed open, and the read at the end of the budget could not confirm it. */
    @Test
    fun aMismatchTheLastReadCannotConfirmIsUnknown() {
        server.candidate = { n ->
            if (n == 0) open(status(CANDIDATE, RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, R1)) else flow { refuse(Status.Code.UNAVAILABLE) }
        }
        assertExit(gate(), EXIT_UNKNOWN_RESTORED)
    }

    @Test
    fun anObjectThatIsGoneIsSuperseded() {
        server.candidate = { flow { refuse(Status.Code.NOT_FOUND) } }
        assertExit(gate(), EXIT_SUPERSEDED)
        assertThat(server.rollbacks).isEmpty()
    }

    /**
     * Admission rewrote the kept release before the create answered, so the create and the rollback agree with each
     * other and only the baseline's own replicas say what was served before.
     */
    @Test
    fun aRestoreToAKeptReleaseThatWasRewrittenIsNotARestore() {
        val other = "stub://chat/r9"
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2)) }
        server.onCreate = {
            release {
                generation = CANDIDATE
                uid = UID
                current = releaseSpec { storageUri = R2 }
                previous = releaseSpec { storageUri = other }
            }
        }
        server.onRollback = {
            release {
                generation = RESTORED
                uid = UID
                current = releaseSpec { storageUri = other }
            }
        }
        server.restored = { ended(ready(RESTORED, other)) }
        assertExit(gate(), EXIT_NOT_RESTORED)
    }

    /** An engine that does not say its address gives the same evidence for two releases, so the answers are compared too. */
    @Test
    fun aRollbackThatWroteAnotherReleaseThanTheCreateKeptIsNotARestore() {
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2)) }
        server.onRollback = {
            release {
                generation = RESTORED
                uid = UID
                current = releaseSpec { storageUri = "stub://chat/r9" }
            }
        }
        assertExit(gate(), EXIT_NOT_RESTORED)
    }

    @Test
    fun aRestoreOnAnotherImageIsNotARestore() {
        server.candidate = { ended(status(CANDIDATE, RolloutState.ROLLOUT_STATE_FAILED, R2)) }
        server.restored = { ended(status(RESTORED, RolloutState.ROLLOUT_STATE_READY, R1, engine = "engine:v2")) }
        assertExit(gate(), EXIT_NOT_RESTORED)
    }

    /** The cancellation arrives while the gate is saying that the object was superseded, after which nothing may be sent. */
    @Test
    fun cancelledAsTheObjectIsSupersededSendsNoRollback() {
        server.candidate = { flow { refuse(Status.Code.ABORTED) } }
        onLine = { if (it.contains("SUPERSEDED")) cancel.complete(Unit) }
        assertExit(gate(), EXIT_SUPERSEDED)
        assertThat(cancel.isCompleted).isTrue()
        assertThat(server.rollbacks).isEmpty()
    }

    /** UNAVAILABLE does not say the rollback was not written. */
    @Test
    fun aCancellationRollbackThatIsNotAnsweredIsNotCalledRefused() {
        server.candidate = {
            flow {
                cancel.complete(Unit)
                awaitCancellation()
            }
        }
        server.onRollback = { refuse(Status.Code.UNAVAILABLE) }
        val outcome = gate()
        assertExit(outcome, EXIT_CANCELLED)
        assertThat(outcome.summary).contains("was not answered").doesNotContain("refused")
    }

    /** The rollback's operation ID is the longer of the two, and the service refuses one above 128 characters. */
    @Test
    fun aRunNameWhoseRollbackWouldBeRefusedIsRefusedBeforeAnythingIsSent() {
        GateRequest("serving-a", "chat", "r2", R2, run = "r".repeat(119))
        for (bad in listOf("r".repeat(120), "", "run 7", "run/7")) {
            assertThatThrownBy { GateRequest("serving-a", "chat", "r2", R2, run = bad) }
                .describedAs(bad).isInstanceOf(IllegalArgumentException::class.java)
        }
    }

    /**
     * The process itself, ended by the signal a cancelled job gets.
     * The port accepts the connection and never answers, so the gate is still waiting for its baseline.
     */
    @Test
    fun aTerminatedProcessExitsAsCancelled(@TempDir dir: File) {
        val out = File(dir, "gate.out")
        ServerSocket(0).use { silent ->
            val java = File(System.getProperty("java.home"), "bin/java").path
            // The output goes to a file, because the pipe of a process that has exited can no longer be read.
            val builder = ProcessBuilder(
                java, "-cp", System.getProperty("java.class.path"),
                "io.github.lkhun9311.gpuaas.controlapi.release.grpc.ReleaseGateKt",
                "127.0.0.1:${silent.localPort}", "serving-a", "chat", "r2", R2,
            ).redirectErrorStream(true).redirectOutput(out)
            builder.environment().apply {
                clear()
                put("RELEASE_CLI_TOKEN", "t")
                put("RELEASE_CLI_TENANT_KEY", "k")
                put("RELEASE_GATE_RUN", "run-7")
            }
            val process = builder.start()
            try {
                // The first line is printed once the gate has started its baseline, so the signal finds it waiting.
                val waitingSince = System.nanoTime()
                while (!out.readText().contains("baseline")) {
                    assertThat(process.isAlive).describedAs(out.readText()).isTrue()
                    assertThat(System.nanoTime() - waitingSince).isLessThan(TimeUnit.SECONDS.toNanos(30))
                    Thread.sleep(50)
                }
                process.destroy()
                assertThat(process.waitFor(30, TimeUnit.SECONDS)).isTrue()
                assertThat(process.exitValue()).describedAs(out.readText()).isEqualTo(EXIT_CANCELLED)
                assertThat(out.readText()).contains("nothing was sent")
            } finally {
                process.destroyForcibly()
            }
        }
    }
}
