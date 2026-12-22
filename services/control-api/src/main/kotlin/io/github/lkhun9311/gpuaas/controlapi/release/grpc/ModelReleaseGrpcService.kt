package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import io.github.lkhun9311.gpuaas.controlapi.grpc.CALLER
import io.github.lkhun9311.gpuaas.controlapi.grpc.ClusterCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.CreateReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ReleaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RollbackReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutState as WireState
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutStatus as WireStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamRolloutRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rolloutCondition
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseIntent
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseResult
import io.github.lkhun9311.gpuaas.controlapi.release.RolloutState
import io.github.lkhun9311.gpuaas.controlapi.release.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.release.port.ModelReleaseUseCase
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.grpc.Status
import io.grpc.StatusException
import java.time.Duration
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.withTimeout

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
    private val calls: ClusterCalls,
    private val maxStream: Duration,
    private val pollInterval: Duration,
) : ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineImplBase() {

    override suspend fun createRelease(request: CreateReleaseRequest): Release {
        val caller = caller()
        val ref = request.deployment
        val r = request.release
        val requested = ModelRelease(r.releaseId, r.storageUri, r.image, r.modelRevision)
        val intent = ReleaseIntent(request.expectedUid, request.expectedGeneration, request.operationId)
        return calls.run { releases.create(caller, ref.namespace, ref.name, requested, intent) }.toProto(intent)
    }

    override suspend fun rollbackRelease(request: RollbackReleaseRequest): Release {
        val caller = caller()
        val ref = request.deployment
        val intent = ReleaseIntent(request.uid, request.generation, request.operationId)
        return calls.run { releases.rollback(caller, ref.namespace, ref.name, intent) }.toProto(intent)
    }

    override fun streamRollout(request: StreamRolloutRequest): Flow<WireStatus> {
        // Read while the call's context is current; the flow body runs later, inside the server's collector.
        val caller = caller()
        return rollout(caller, request)
    }

    /**
     * Sends a message for each change and ends after the target generation's READY or FAILED.
     * Each read goes through the use case, so the namespace check is made again on every poll and a policy change
     * that moves the tenant away ends the stream PERMISSION_DENIED.
     * A newer generation ends it ABORTED without a message, because the status then describes a spec the caller did
     * not ask about, and a READY read off it would be a release that never served.
     */
    private fun rollout(caller: Caller?, request: StreamRolloutRequest): Flow<WireStatus> = flow {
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
                    val msg = s.toProto(target, state)
                    if (msg != last) {
                        emit(msg)
                        last = msg
                    }
                    if (state.terminal()) {
                        return@withTimeout
                    }
                    delay(minOf(pollInterval.toMillis(), left().coerceAtLeast(0)))
                }
            }
        } catch (e: TimeoutCancellationException) {
            throw streamCapReached()
        }
    }

    private fun caller(): Caller? = CALLER.get()?.principal as? Caller
}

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

private fun ReleaseResult.toProto(intent: ReleaseIntent): Release {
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
        operationId = intent.operationId
    }
}

private fun RolloutStatus.toProto(target: Long, state: RolloutState): WireStatus {
    val s = this
    return rolloutStatus {
        targetGeneration = target
        generation = s.generation()
        observedGeneration = s.observedGeneration()
        phase = s.phase()
        readyReplicas = s.readyReplicas()
        uid = s.uid()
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
        }
    }
}
