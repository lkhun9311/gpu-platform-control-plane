package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException
import io.github.lkhun9311.gpuaas.controlapi.grpc.CALLER
import io.github.lkhun9311.gpuaas.controlapi.grpc.ClusterCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.DrainsOnStop
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.CreateReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.DeploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ReleaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RollbackReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutState as WireState
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutStatus as WireStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ServedRevision as WireServed
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamRolloutRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rolloutCondition
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.servedReplica
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.servedRevision
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseAttempt
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseIntent
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseResult
import io.github.lkhun9311.gpuaas.controlapi.release.RolloutState
import io.github.lkhun9311.gpuaas.controlapi.release.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.release.ServedCheck
import io.github.lkhun9311.gpuaas.controlapi.release.TenantApiKey
import io.github.lkhun9311.gpuaas.controlapi.release.port.ModelReleaseUseCase
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedRevisionUseCase
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.grpc.Context
import io.grpc.Status
import io.grpc.StatusException
import java.time.Duration
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.job
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import kotlinx.coroutines.withTimeoutOrNull
import org.slf4j.LoggerFactory

/**
 * The gRPC adapter for [ModelReleaseUseCase]; who may write where, and what a release writes, are the use case's.
 *
 * StreamRollout reads the object every [pollInterval] rather than watching it.
 * A read cannot miss the state it returns, whereas a watch that closes, or answers 410 Gone, must be re-listed and
 * resumed correctly to not skip the one event that ends the stream; for a stream of minutes the poll is the simpler
 * correct one, at the cost of one GET per interval and states shorter than an interval going unseen.
 */
class ModelReleaseGrpcService(
    private val releases: ModelReleaseUseCase,
    private val served: ServedRevisionUseCase,
    private val journal: ReleaseJournal,
    private val calls: ClusterCalls,
    private val maxStream: Duration,
    private val pollInterval: Duration,
    private val servedInterval: Duration,
) : ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineImplBase(), DrainsOnStop {

    private val log = LoggerFactory.getLogger(ModelReleaseGrpcService::class.java)

    // Apart from any call, so a record is written although its caller went away or was answered.
    // One lost to a shutdown leaves its intent open, which the reconciler completes.
    private val records = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    override suspend fun createRelease(request: CreateReleaseRequest): Release {
        val ref = request.deployment
        val r = request.release
        val requested = ModelRelease(r.releaseId, r.storageUri, r.image, r.modelRevision)
        val intent = ReleaseIntent(request.expectedUid, request.expectedGeneration, request.operationId)
        val attempt = ReleaseAttempt.create(writer(), ref.namespace, ref.name, requested, intent)
        return recorded(attempt) { releases.create(attempt) }
    }

    override suspend fun rollbackRelease(request: RollbackReleaseRequest): Release {
        val ref = request.deployment
        val intent = ReleaseIntent(request.uid, request.generation, request.operationId)
        val attempt = ReleaseAttempt.rollback(writer(), ref.namespace, ref.name, intent)
        return recorded(attempt) { releases.rollback(attempt) }
    }

    /** Waits for the records of calls already answered, while the database they go to is still open. */
    override fun drain(atMost: Duration) {
        runBlocking {
            withTimeoutOrNull(atMost.toMillis()) { records.coroutineContext.job.children.forEach { it.join() } }
                ?: log.warn("release records were still being written after {} at shutdown", atMost)
        }
    }

    /** The interceptor lets no call through without a caller, and a write without one could not be recorded. */
    private fun writer(): Caller = caller()
        ?: throw StatusException(Status.PERMISSION_DENIED.withDescription("not permitted for this caller"))

    /**
     * Runs a write and records how it ended, whichever way that was.
     * It is done here and not in the use case, because only here is the status code the caller gets known.
     */
    private suspend fun recorded(attempt: ReleaseAttempt, call: () -> ReleaseResult): Release {
        val started = System.nanoTime()
        var code = Status.Code.UNKNOWN
        try {
            val result = calls.run(block = call)
            code = Status.Code.OK
            return result.toProto()
        } catch (e: StatusException) {
            code = e.status.code
            throw e
        } catch (e: CancellationException) {
            // The caller went away or its deadline passed, and what the call did until then is still recorded.
            code = Status.Code.CANCELLED
            throw e
        } finally {
            // A record is normally there before its answer, so a caller that looks for it finds it.
            // The wait takes at most half of what is left, because an answer that arrives after the deadline tells the
            // caller that a release logged as OK had failed.
            // The record goes on without the answer, and if the process dies first the reconciler completes it.
            val record = records.launch { complete(attempt, code) }
            val wait = minOf(calls.leftSince(started) / 2, MAX_RECORD_WAIT_MILLIS)
            withContext(NonCancellable) { withTimeoutOrNull(wait) { record.join() } }
        }
    }

    /**
     * A record that cannot be written changes no answer: what the call did is done.
     * An attempt that wrote has its intent in the journal, and the reconciler completes it from the object.
     */
    private fun complete(attempt: ReleaseAttempt, code: Status.Code) {
        try {
            journal.complete(attempt, code.name)
        } catch (e: Exception) {
            log.error(
                "the outcome of release attempt {} on {}/{} was not recorded: {} {}",
                attempt.id(), attempt.namespace(), attempt.name(), code, attempt.effect(), e,
            )
        }
    }

    override fun streamRollout(request: StreamRolloutRequest): Flow<WireStatus> {
        // Read while the call's context is current; the flow body runs later, inside the server's collector.
        val caller = caller()
        // The generated message prints its fields, so the key leaves it here and nothing below holds a request with one.
        val key = try {
            TenantApiKey.of(request.tenantApiKey)
        } catch (e: InvalidRequestException) {
            throw StatusException(Status.INVALID_ARGUMENT.withDescription(e.message))
        }
        return rollout(caller, request.toBuilder().clearTenantApiKey().build(), key)
    }

    /**
     * Sends a message for each change and ends after the target generation's READY or FAILED.
     * Each read goes through the use case, so the namespace check is made again on every poll and a policy change
     * that moves the tenant away ends the stream PERMISSION_DENIED.
     * A newer generation ends it ABORTED without a message, because the status then describes a spec the caller did
     * not ask about, and a READY read off it would be a release that never served.
     *
     * A Ready status is not sent as READY until every serving replica has answered with the release.
     * An unchanged status is asked about again only after [servedInterval], and polled in between as before, so a newer
     * generation still ends the stream at once.
     */
    private fun rollout(caller: Caller?, request: StreamRolloutRequest, key: TenantApiKey): Flow<WireStatus> = flow {
        val started = System.nanoTime()
        val ref = request.deployment
        if (request.generation < 0) {
            throw StatusException(Status.INVALID_ARGUMENT.withDescription("generation must not be negative"))
        }
        var target = request.generation
        val capMillis = maxStream.toMillis()
        fun left() = capMillis - TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - started)
        var last: WireStatus? = null
        // The UID the stream follows: the caller's, or the first one read.
        // A generation alone cannot tell this object from one deleted and created again, whose generations restart.
        var uid = request.uid
        var checked: RolloutStatus? = null
        var check: ServedCheck? = null
        var checkedAt = 0L
        try {
            withTimeout(capMillis) {
                while (true) {
                    if (left() <= 0) {
                        throw streamCapReached()
                    }
                    val s = calls.run(left()) { releases.status(caller, ref.namespace, ref.name) }
                    if (uid.isEmpty()) {
                        uid = s.uid()
                    } else if (uid != s.uid()) {
                        throw StatusException(
                            Status.FAILED_PRECONDITION.withDescription(
                                "the InferenceDeployment was deleted and created again; it is not the one followed",
                            ),
                        )
                    }
                    if (target == 0L) {
                        target = s.generation()
                    }
                    if (s.generation() > target) {
                        throw StatusException(
                            Status.ABORTED.withDescription(
                                "generation $target was superseded by generation ${s.generation()}; follow that one",
                            ),
                        )
                    }
                    if (s.generation() < target) {
                        // The object is younger than the generation asked for, so it was deleted and created again.
                        throw StatusException(
                            Status.FAILED_PRECONDITION.withDescription(
                                "the object is at generation ${s.generation()}, before $target; it was recreated",
                            ),
                        )
                    }
                    val state = s.stateFor(target)
                    // The controller calls a deployment scaled to zero Ready, and READY here means a replica serves
                    // the generation, so that reading ends the stream instead of being reported as READY.
                    if (state == RolloutState.READY && s.readyReplicas() == 0) {
                        throw StatusException(
                            Status.FAILED_PRECONDITION.withDescription(
                                "the deployment is Ready with no ready replica (scaled to zero); nothing serves generation $target",
                            ),
                        )
                    }
                    if (state == RolloutState.READY) {
                        val due = System.nanoTime() - checkedAt >= servedInterval.toNanos()
                        if (check == null || s != checked || due) {
                            check = servedCheck(caller, ref, s, key, left())
                            checked = s
                            checkedAt = System.nanoTime()
                        }
                    } else {
                        check = null
                    }
                    val reported = check?.let { RolloutState.of(it.verdict()) } ?: state
                    val msg = s.toProto(target, reported, check)
                    if (msg != last) {
                        emit(msg)
                        last = msg
                    }
                    if (reported.terminal() || check?.mayChange() == false) {
                        return@withTimeout
                    }
                    delay(minOf(pollInterval.toMillis(), left().coerceAtLeast(0)))
                }
            }
        } catch (e: TimeoutCancellationException) {
            throw streamCapReached()
        }
    }

    /**
     * One check, which is UNVERIFIED and not the end of the stream when it alone took too long.
     * The stream's own cap and the caller's deadline still end the stream, because no later check could run.
     */
    private suspend fun servedCheck(
        caller: Caller?,
        ref: DeploymentRef,
        at: RolloutStatus,
        tenantApiKey: TenantApiKey,
        leftMillis: Long,
    ): ServedCheck {
        val started = System.nanoTime()
        return try {
            calls.run(leftMillis) { served.check(caller, ref.namespace, ref.name, at, tenantApiKey) }
        } catch (e: StatusException) {
            val spent = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - started)
            val callerDone = Context.current().deadline?.isExpired == true
            if (e.status.code != Status.Code.DEADLINE_EXCEEDED || callerDone || spent >= leftMillis) {
                throw e
            }
            ServedCheck.unverified("the check took longer than one call may")
        }
    }

    private fun caller(): Caller? = CALLER.get()?.principal as? Caller
}

/** The longest an answer waits for its audit record; an insert takes milliseconds, and this is a setting, not a measurement. */
private const val MAX_RECORD_WAIT_MILLIS = 1_000L

private fun streamCapReached() = StatusException(
    Status.DEADLINE_EXCEEDED.withDescription("the server's stream limit was reached; open the stream again to keep following"),
)

private fun ModelRelease.toProto(): ReleaseSpec {
    val r = this
    return releaseSpec {
        releaseId = r.id()
        storageUri = r.storageUri()
        image = r.image()
        modelRevision = r.modelRevision()
    }
}

private fun ReleaseResult.toProto(): Release {
    val r = this
    return release {
        deployment = deploymentRef {
            namespace = r.namespace()
            name = r.name()
        }
        generation = r.generation()
        uid = r.uid()
        current = r.current().toProto()
        r.previous()?.let { previous = it.toProto() }
        operationId = r.operationId()
    }
}

private fun ServedCheck.toProto(): WireServed {
    val c = this
    return servedRevision {
        reason = c.reason()
        replicas += c.replicas().map { r ->
            servedReplica {
                pod = r.pod()
                podUid = r.podUid()
                matches = r.matches()
                reason = r.reason()
                storageUri = r.storageUri()
                modelRevision = r.modelRevision()
                image = r.image()
                imageId = r.imageId()
                differs = r.differs()
            }
        }
    }
}

private fun RolloutStatus.toProto(target: Long, state: RolloutState, check: ServedCheck?): WireStatus {
    val s = this
    return rolloutStatus {
        targetGeneration = target
        generation = s.generation()
        observedGeneration = s.observedGeneration()
        phase = s.phase()
        readyReplicas = s.readyReplicas()
        uid = s.uid()
        check?.let { served = it.toProto() }
        s.available()?.let { c ->
            available = rolloutCondition {
                type = "Available"
                status = c.status()
                reason = c.reason()
                message = c.message()
                observedGeneration = c.observedGeneration()
            }
        }
        this.state = when (state) {
            RolloutState.NOT_OBSERVED -> WireState.ROLLOUT_STATE_NOT_OBSERVED
            RolloutState.PENDING -> WireState.ROLLOUT_STATE_PENDING
            RolloutState.PROGRESSING -> WireState.ROLLOUT_STATE_PROGRESSING
            RolloutState.READY -> WireState.ROLLOUT_STATE_READY
            RolloutState.FAILED -> WireState.ROLLOUT_STATE_FAILED
            RolloutState.SERVED_MISMATCH -> WireState.ROLLOUT_STATE_SERVED_MISMATCH
            RolloutState.UNVERIFIED -> WireState.ROLLOUT_STATE_UNVERIFIED
        }
    }
}
