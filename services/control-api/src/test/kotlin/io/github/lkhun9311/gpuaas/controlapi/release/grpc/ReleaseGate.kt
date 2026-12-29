package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import com.fasterxml.jackson.databind.ObjectMapper
import com.google.protobuf.util.JsonFormat
import io.github.lkhun9311.gpuaas.controlapi.grpc.AUTHORIZATION
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutState
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.createReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rollbackReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.streamRolloutRequest
import io.grpc.ManagedChannel
import io.grpc.Metadata
import io.grpc.Status
import io.grpc.StatusException
import java.io.File
import java.io.IOException
import java.time.Duration
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import kotlin.system.exitProcess
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.firstOrNull
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.selects.select
import kotlinx.coroutines.withTimeoutOrNull

/** What the gate releases, and the name of this run, which its two operation IDs start with. */
internal class GateRequest(
    val namespace: String,
    val name: String,
    val releaseId: String,
    val storageUri: String,
    val run: String,
    val image: String = "",
    val revision: String = "",
) {
    init {
        // The service takes operation IDs of up to 128 characters, and the longer of the two suffixes has nine.
        // A run name that fitted the create and not the rollback would write a candidate that cannot be restored.
        require(RUN_NAME.matches(run)) { "the run name must be 1 to 119 letters, digits, dots, underscores, colons or hyphens" }
    }

    private companion object {
        val RUN_NAME = Regex("[A-Za-z0-9._:-]{1,119}")
    }
}

/** How long each step may take; the gate ends every wait itself and never relies on the server to do so. */
internal class GateBudgets(
    val baseline: Duration,
    val candidate: Duration,
    val restore: Duration,
    val call: Duration,
    val backoff: Duration,
    val cancelRollback: Duration = Duration.ofSeconds(5),
)

/** The exit code and one line that says what was established. */
internal class GateOutcome(val code: Int, val summary: String)

internal const val EXIT_SERVED = 0
internal const val EXIT_NOT_WRITTEN = 3
internal const val EXIT_FAILED_RESTORED = 10
internal const val EXIT_SUPERSEDED = 11
internal const val EXIT_NOT_RESTORED = 12
internal const val EXIT_UNKNOWN_RESTORED = 13
internal const val EXIT_CANCELLED = 14

/** A write refused ABORTED is sent this many times before the object is taken as moved. */
private const val ABORTED_ATTEMPTS = 3

/** A write is sent again for this many call deadlines while its answer is a code that sending again may cure. */
private const val WRITE_WINDOW_CALLS = 3

/** The codes after which the same call may be sent again, and after which a write may or may not have landed. */
private val TRANSIENT = setOf(
    Status.Code.UNAVAILABLE, Status.Code.DEADLINE_EXCEEDED, Status.Code.UNKNOWN, Status.Code.INTERNAL,
    Status.Code.RESOURCE_EXHAUSTED, Status.Code.CANCELLED,
)

/** The states that say the release is not served, as opposed to not known. */
private val NOT_SERVED = setOf(
    RolloutState.ROLLOUT_STATE_FAILED, RolloutState.ROLLOUT_STATE_PENDING, RolloutState.ROLLOUT_STATE_PROGRESSING,
    RolloutState.ROLLOUT_STATE_NOT_OBSERVED, RolloutState.ROLLOUT_STATE_SERVED_MISMATCH,
)

private enum class Verdict { PASS, FAIL, UNKNOWN, SUPERSEDED }

/** A verdict, why, and the READY message when the verdict is PASS. */
private class Followed(val verdict: Verdict, val why: String, val ready: RolloutStatus? = null)

/** A write's answer, or the last refusal, and whether an attempt before it may have landed. */
private class Written(val release: Release?, val refusal: Status?, val ambiguous: Boolean)

/** How far the job has written, which is all a cancellation needs to know. */
private enum class Phase { NOTHING_SENT, CREATE_SENT, RELEASED, ROLLBACK_SENT, ROLLBACK_ANSWERED }

/**
 * Releases [request] and returns what was established about it.
 * docs/superpowers/specs/2026-12-29-release-gate-design.md gives each exit code and the reason for each rule.
 *
 * @param cancel completed when the job is cancelled; the gate then stops and sends at most one guarded rollback
 * @param emit takes one JSON line for each step and each streamed message
 */
internal suspend fun runGate(
    stub: ModelReleaseServiceCoroutineStub,
    headers: Metadata,
    request: GateRequest,
    tenantKey: String,
    budgets: GateBudgets,
    cancel: CompletableDeferred<Unit> = CompletableDeferred(),
    emit: (String) -> Unit = {},
): GateOutcome = coroutineScope {
    val gate = Gate(stub, headers, request, tenantKey, budgets, cancel, emit)
    val run = async { gate.run() }
    // Whichever comes first decides, and a run that has already returned is not turned into a cancellation.
    val cancelled = select {
        run.onAwait { false }
        cancel.onAwait { true }
    }
    if (!cancelled) {
        return@coroutineScope run.await()
    }
    run.cancelAndJoin()
    // A run that reached its end while the cancellation arrived keeps its own outcome.
    // Its verdict may be that the object was superseded, after which no rollback may be sent.
    if (!run.isCancelled) {
        return@coroutineScope run.await()
    }
    gate.cancelled()
}

private class Gate(
    private val stub: ModelReleaseServiceCoroutineStub,
    private val headers: Metadata,
    private val request: GateRequest,
    private val tenantKey: String,
    private val budgets: GateBudgets,
    private val cancel: CompletableDeferred<Unit>,
    private val emit: (String) -> Unit,
) {
    private val ref = deploymentRef {
        namespace = request.namespace
        name = request.name
    }
    private val printer = JsonFormat.printer().omittingInsignificantWhitespace().includingDefaultValueFields()
    private val json = ObjectMapper()

    @Volatile
    private var phase = Phase.NOTHING_SENT

    @Volatile
    private var released: Release? = null

    private fun step(name: String, fields: Map<String, Any?> = emptyMap()) =
        emit(json.writeValueAsString(mapOf("step" to name) + fields))

    private fun call() = stub.withDeadlineAfter(budgets.call.toMillis(), TimeUnit.MILLISECONDS)

    suspend fun run(): GateOutcome {
        step("baseline")
        val baseline = follow("baseline", "", 0, budgets.baseline)
        val served = baseline.ready
            ?: return GateOutcome(EXIT_NOT_WRITTEN, "the baseline is not verified served (${baseline.why}); nothing was written")
        val before = evidence(served)

        step("create", mapOf("expectedUid" to served.uid, "expectedGeneration" to served.targetGeneration))
        // The cancellation is acted on at the next wait, which would be the create itself, so it is asked for here.
        // Nothing suspends between this line and the call, so a create is never sent after this check has passed it by.
        if (cancel.isCompleted) {
            awaitCancellation()
        }
        phase = Phase.CREATE_SENT
        val created = write("create") {
            call().createRelease(
                createReleaseRequest {
                    deployment = ref
                    release = releaseSpec {
                        releaseId = request.releaseId
                        storageUri = request.storageUri
                        image = request.image
                        modelRevision = request.revision
                    }
                    expectedUid = served.uid
                    expectedGeneration = served.targetGeneration
                    operationId = "${request.run}-create"
                },
                headers,
            )
        }
        val candidate = created.release ?: return notCreated(created)
        if (candidate.generation <= served.targetGeneration) {
            // The service answers the generation from before the write when admission turned the release back into
            // what was served.
            // A rollback of that generation would revert the release that was there before this job.
            return GateOutcome(
                EXIT_NOT_WRITTEN,
                "the create was answered at the baseline's generation ${candidate.generation}, so nothing was written and nothing is rolled back",
            )
        }
        released = candidate
        phase = Phase.RELEASED

        val verdict = differs(candidate)?.let { Followed(Verdict.FAIL, it) }
            ?: follow("candidate", candidate.uid, candidate.generation, budgets.candidate)
        step("verdict", mapOf("verdict" to verdict.verdict.name, "why" to verdict.why))
        return when (verdict.verdict) {
            Verdict.PASS -> GateOutcome(EXIT_SERVED, "the candidate is served by every replica at generation ${candidate.generation}")
            Verdict.SUPERSEDED -> GateOutcome(
                EXIT_SUPERSEDED,
                "the object left generation ${candidate.generation} (${verdict.why}); nothing was rolled back",
            )
            Verdict.FAIL, Verdict.UNKNOWN -> restore(candidate, verdict, before)
        }
    }

    /** What is said of a create that gave no release. */
    private fun notCreated(created: Written): GateOutcome {
        val code = created.refusal?.code
        return when {
            // An attempt that may have landed leaves no generation to restore, whatever the last refusal says.
            created.ambiguous -> GateOutcome(
                EXIT_NOT_RESTORED,
                "the create was not answered (last $code); the candidate may be written, and nothing was rolled back",
            )
            code == Status.Code.ABORTED -> GateOutcome(
                EXIT_SUPERSEDED, "the object moved past the baseline before the create (ABORTED); nothing was written",
            )
            else -> GateOutcome(
                EXIT_NOT_WRITTEN, "the create was refused ($code: ${created.refusal?.description}); nothing was written",
            )
        }
    }

    /** Why the answered release is not the one asked for, or null when it is. */
    private fun differs(candidate: Release): String? {
        val current = candidate.current
        return when {
            current.storageUri != request.storageUri -> "the create answered the address ${current.storageUri}"
            request.image.isNotEmpty() && current.image != request.image -> "the create answered the image ${current.image}"
            request.revision.isNotEmpty() && current.modelRevision != request.revision ->
                "the create answered the revision ${current.modelRevision}"
            else -> null
        }
    }

    private suspend fun restore(candidate: Release, verdict: Followed, before: Set<List<String>>): GateOutcome {
        val what = if (verdict.verdict == Verdict.FAIL) "failed" else "could not be verified"
        val said = "the candidate $what (${verdict.why})"
        phase = Phase.ROLLBACK_SENT
        step("rollback", mapOf("uid" to candidate.uid, "generation" to candidate.generation))
        val rolled = write("rollback") {
            call().rollbackRelease(
                rollbackReleaseRequest {
                    deployment = ref
                    uid = candidate.uid
                    generation = candidate.generation
                    operationId = "${request.run}-rollback"
                },
                headers,
            )
        }
        val back = rolled.release ?: return when {
            rolled.refusal?.code == Status.Code.ABORTED && !rolled.ambiguous -> GateOutcome(
                EXIT_SUPERSEDED, "$said; the object left generation ${candidate.generation} before the rollback, which wrote nothing",
            )
            else -> GateOutcome(EXIT_NOT_RESTORED, "$said; the rollback was not answered or was refused (${rolled.refusal?.code})")
        }
        phase = Phase.ROLLBACK_ANSWERED
        val restored = follow("restore", back.uid, back.generation, budgets.restore)
        val kept = candidate.previous
        return when {
            // An engine that does not say its address leaves the comparison with the baseline without one, so the
            // release the rollback wrote must also be the one the create said it kept.
            back.current.storageUri != kept.storageUri || back.current.modelRevision != kept.modelRevision ||
                back.current.image != kept.image -> GateOutcome(
                EXIT_NOT_RESTORED, "$said; the rollback wrote ${back.current.storageUri}, and the create had kept ${kept.storageUri}",
            )
            restored.verdict == Verdict.SUPERSEDED -> GateOutcome(
                EXIT_SUPERSEDED, "$said; the rollback was written and the object then left its generation (${restored.why})",
            )
            restored.ready == null -> GateOutcome(EXIT_NOT_RESTORED, "$said; the rollback is not verified served (${restored.why})")
            // READY says the replicas serve what the object holds, and only this says that it is what was there before.
            evidence(restored.ready) != before -> GateOutcome(
                EXIT_NOT_RESTORED, "$said; the replicas now say ${evidence(restored.ready)} and said $before at the baseline",
            )
            verdict.verdict == Verdict.FAIL -> GateOutcome(EXIT_FAILED_RESTORED, "$said; the baseline is verified served again")
            else -> GateOutcome(EXIT_UNKNOWN_RESTORED, "$said; the baseline is verified served again")
        }
    }

    /**
     * What the job says once it was cancelled, after one guarded rollback when a release is known and unjudged.
     * It runs after the gate's own work has stopped, so the phase no longer moves.
     */
    suspend fun cancelled(): GateOutcome {
        val candidate = released
        val said = when (phase) {
            Phase.NOTHING_SENT -> "nothing was sent"
            Phase.CREATE_SENT -> "the create was sent and answered no release, so the candidate may be written; no rollback was sent"
            Phase.ROLLBACK_SENT -> "a rollback was sent and answered no release; it is not verified"
            Phase.ROLLBACK_ANSWERED -> "a rollback was written; it is not verified served"
            Phase.RELEASED -> {
                step("rollback", mapOf("uid" to candidate!!.uid, "generation" to candidate.generation, "cancelled" to true))
                val answer = withTimeoutOrNull(budgets.cancelRollback.toMillis()) {
                    try {
                        stub.withDeadlineAfter(budgets.cancelRollback.toMillis(), TimeUnit.MILLISECONDS).rollbackRelease(
                            rollbackReleaseRequest {
                                deployment = ref
                                uid = candidate.uid
                                generation = candidate.generation
                                operationId = "${request.run}-rollback"
                            },
                            headers,
                        )
                        "was written"
                    } catch (e: StatusException) {
                        // After one of these codes the write may have landed all the same.
                        if (e.status.code in TRANSIENT) "was not answered (${e.status.code})" else "was refused (${e.status.code})"
                    }
                } ?: "was not answered"
                "the candidate was written at generation ${candidate.generation}; one rollback was sent and $answer; it is not verified"
            }
        }
        return GateOutcome(EXIT_CANCELLED, "cancelled: $said")
    }

    /**
     * Sends one write until it is answered, for as long as the answer is a code that may be cured by sending it again.
     * Every attempt is the same request under the same operation ID, so the service applies it at most once.
     */
    private suspend fun write(what: String, send: suspend () -> Release): Written {
        // Long enough for the API to come back after a restart, which one call's deadline is not.
        val end = System.nanoTime() + budgets.call.toNanos() * WRITE_WINDOW_CALLS
        var ambiguous = false
        var aborted = 0
        while (true) {
            try {
                val answer = send()
                emit("""{"$what":${printer.print(answer)}}""")
                return Written(answer, null, ambiguous)
            } catch (e: StatusException) {
                emit("""{"$what":${errorLine(e)}}""")
                when (e.status.code) {
                    in TRANSIENT -> {
                        ambiguous = true
                        if (System.nanoTime() >= end) return Written(null, e.status, true)
                    }
                    // The service gives ABORTED both for an object that moved and for an update that met another
                    // writer's, such as the controller's status, so one of them does not show that the release moved.
                    Status.Code.ABORTED -> if (++aborted >= ABORTED_ATTEMPTS) return Written(null, e.status, ambiguous)
                    else -> return Written(null, e.status, ambiguous)
                }
            }
            delay(budgets.backoff.toMillis())
        }
    }

    /**
     * Follows one generation until a final state or the end of [budget].
     * A [generation] of 0 follows whatever the object is at, and pins the first message's UID and generation.
     */
    private suspend fun follow(what: String, uid: String, generation: Long, budget: Duration): Followed {
        val end = System.nanoTime() + budget.toNanos()
        var pinnedUid = uid
        var pinned = generation
        while (true) {
            val left = Duration.ofNanos(end - System.nanoTime())
            if (left <= Duration.ZERO) break
            // Null when the budget ended while the stream was open.
            val seen = withTimeoutOrNull(left.toMillis()) { read(what, pinnedUid, pinned, left, first = false) } ?: break
            if (pinned == 0L && seen.pinned != null) {
                pinnedUid = seen.pinned.uid
                pinned = seen.pinned.targetGeneration
            }
            seen.verdict?.let { return it }
            delay(minOf(budgets.backoff.toMillis(), maxOf(0, Duration.ofNanos(end - System.nanoTime()).toMillis())))
        }
        // What an earlier stream showed may be minutes old or from before an outage, so the end of the budget is
        // judged by one read made now.
        val last = withTimeoutOrNull(budgets.call.toMillis()) { read(what, pinnedUid, pinned, budgets.call, first = true) }
        return last?.verdict ?: Followed(Verdict.UNKNOWN, "nothing could be read when the budget of ${budget.toSeconds()} s ended")
    }

    /** What one opened stream gave: a verdict, or none when it should be opened again. */
    private class Seen(val verdict: Followed?, val pinned: RolloutStatus?)

    /**
     * Opens the stream once.
     *
     * @param first true to judge by the first message that counts, which is how the end of a budget is read
     */
    private suspend fun read(what: String, uid: String, generation: Long, limit: Duration, first: Boolean): Seen {
        var verdict: Followed? = null
        var pinned: RolloutStatus? = null
        var last: RolloutState? = null
        try {
            stub.withDeadlineAfter(limit.toMillis() + budgets.call.toMillis(), TimeUnit.MILLISECONDS).streamRollout(
                streamRolloutRequest {
                    deployment = ref
                    this.generation = generation
                    this.uid = uid
                    tenantApiKey = tenantKey
                },
                headers,
            ).firstOrNull { m ->
                emit("""{"stream":"$what","message":${printer.print(m)}}""")
                val followedUid = pinned?.uid ?: uid
                val followed = pinned?.targetGeneration ?: generation
                // A message of another object or another generation says nothing of the one followed.
                if ((followedUid.isNotEmpty() && m.uid != followedUid) || (followed != 0L && m.targetGeneration != followed)) {
                    return@firstOrNull false
                }
                pinned = pinned ?: m
                last = m.state
                val atTheEnd = "${m.state.name.removePrefix("ROLLOUT_STATE_")} when the budget ended: ${m.served.reason}"
                verdict = when {
                    m.generation > m.targetGeneration ->
                        Followed(Verdict.SUPERSEDED, "the object is at generation ${m.generation}")
                    m.state == RolloutState.ROLLOUT_STATE_READY -> Followed(Verdict.PASS, "READY", m)
                    m.state == RolloutState.ROLLOUT_STATE_FAILED -> Followed(Verdict.FAIL, "FAILED: ${m.available.message}")
                    first && m.state in NOT_SERVED -> Followed(Verdict.FAIL, atTheEnd)
                    first -> Followed(Verdict.UNKNOWN, atTheEnd)
                    else -> null
                }
                verdict != null
            }
        } catch (e: StatusException) {
            emit("""{"stream":"$what","message":${errorLine(e)}}""")
            return when (e.status.code) {
                Status.Code.ABORTED, Status.Code.NOT_FOUND ->
                    Seen(Followed(Verdict.SUPERSEDED, "${e.status.code}: ${e.status.description}"), pinned)
                in TRANSIENT -> Seen(if (first) Followed(Verdict.UNKNOWN, "the stream answered ${e.status.code}") else null, pinned)
                else -> Seen(Followed(Verdict.UNKNOWN, "the stream was refused, ${e.status.code}: ${e.status.description}"), pinned)
            }
        }
        if (verdict == null && (first || last == RolloutState.ROLLOUT_STATE_UNVERIFIED)) {
            // The service ends a stream after UNVERIFIED only when no later check can succeed.
            verdict = Followed(Verdict.UNKNOWN, "the stream ended ${if (last == null) "with nothing" else "after UNVERIFIED"}")
        }
        return Seen(verdict, pinned)
    }

    /** What each replica said it serves, without the Pod names, which a rollout changes. */
    private fun evidence(ready: RolloutStatus): Set<List<String>> =
        ready.served.replicasList.map { listOf(it.storageUri, it.modelRevision, it.image) }.toSet()
}

private const val MAX_BUDGET_SECONDS = 86_400L

private fun seconds(name: String, default: Long): Duration {
    val text = System.getenv(name) ?: return Duration.ofSeconds(default)
    val value = text.toLongOrNull()
    // The upper bound keeps the arithmetic on the budget from overflowing after the candidate is written.
    require(value != null && value in 1..MAX_BUDGET_SECONDS) { "$name is not a number of seconds from 1 to $MAX_BUDGET_SECONDS" }
    return Duration.ofSeconds(value)
}

/**
 * The release job of a pipeline: one candidate, released, verified and restored through ModelReleaseService alone.
 *
 *   <host:port> <namespace> <name> <release id> <storage uri>
 *
 * RELEASE_CLI_TOKEN, RELEASE_CLI_CA_FILE and RELEASE_CLI_SERVER_NAME are read as ReleaseCli reads them.
 * RELEASE_CLI_TENANT_KEY is required, because no rollout is READY without it and the gate could then only fail.
 * RELEASE_GATE_RUN names this run and must differ between runs; the two operation IDs are made from it.
 * RELEASE_GATE_IMAGE and RELEASE_CLI_MODEL_REVISION are the candidate's image and revision when it changes them.
 * RELEASE_GATE_BASELINE_SECONDS, RELEASE_GATE_CANDIDATE_SECONDS and RELEASE_GATE_RESTORE_SECONDS are the budgets.
 * Each step and each streamed message is one JSON line on stdout, and the last line is {"gate": {"exit": ..., "summary": ...}}.
 * The exit codes are those of docs/superpowers/specs/2026-12-29-release-gate-design.md.
 */
fun main(args: Array<String>) {
    val env = System.getenv()
    val request: GateRequest
    val budgets: GateBudgets
    val channel: ManagedChannel
    try {
        require(args.size == 5) { "usage: <host:port> <namespace> <name> <release id> <storage uri>" }
        for (name in listOf("RELEASE_CLI_TOKEN", "RELEASE_CLI_TENANT_KEY", "RELEASE_GATE_RUN")) {
            require(!env[name].isNullOrBlank()) { "$name is not set" }
        }
        request = GateRequest(
            args[1], args[2], args[3], args[4], run = env.getValue("RELEASE_GATE_RUN"),
            image = env["RELEASE_GATE_IMAGE"] ?: "", revision = env["RELEASE_CLI_MODEL_REVISION"] ?: "",
        )
        budgets = GateBudgets(
            baseline = seconds("RELEASE_GATE_BASELINE_SECONDS", 120),
            candidate = seconds("RELEASE_GATE_CANDIDATE_SECONDS", 600),
            restore = seconds("RELEASE_GATE_RESTORE_SECONDS", 600),
            call = CALL_DEADLINE,
            backoff = Duration.ofSeconds(2),
        )
        // A CA file that cannot be read fails here, before anything is sent.
        channel = releaseChannel(args[0], env["RELEASE_CLI_CA_FILE"]?.let(::File), env["RELEASE_CLI_SERVER_NAME"])
    } catch (e: IllegalArgumentException) {
        System.err.println(e.message)
        exitProcess(2)
    } catch (e: IOException) {
        System.err.println("the channel could not be made: ${e.message}")
        exitProcess(2)
    }
    val headers = Metadata().apply { put(AUTHORIZATION, "Bearer ${env.getValue("RELEASE_CLI_TOKEN")}") }
    val cancel = CompletableDeferred<Unit>()
    val done = CountDownLatch(1)
    val exit = AtomicInteger(EXIT_CANCELLED)
    // A cancelled job gets a signal and a few seconds.
    // The JVM would exit with the signal's own code as soon as this hook returns, so the hook waits for the gate's last
    // line and then ends the process with the gate's code.
    Runtime.getRuntime().addShutdownHook(
        Thread {
            if (done.count > 0) {
                cancel.complete(Unit)
                done.await(8, TimeUnit.SECONDS)
                Runtime.getRuntime().halt(exit.get())
            }
        },
    )
    val outcome = runBlocking {
        runGate(ModelReleaseServiceCoroutineStub(channel), headers, request, env.getValue("RELEASE_CLI_TENANT_KEY"), budgets, cancel) {
            println(it)
            System.out.flush()
        }
    }
    println(ObjectMapper().writeValueAsString(mapOf("gate" to mapOf("exit" to outcome.code, "summary" to outcome.summary))))
    System.out.flush()
    exit.set(outcome.code)
    done.countDown()
    channel.shutdownNow()
    // During a shutdown this call blocks, and the hook above ends the process with the same code.
    exitProcess(outcome.code)
}
