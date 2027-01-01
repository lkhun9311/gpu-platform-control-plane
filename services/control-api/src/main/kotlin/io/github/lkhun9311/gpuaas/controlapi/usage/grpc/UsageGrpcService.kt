package io.github.lkhun9311.gpuaas.controlapi.usage.grpc

import io.github.lkhun9311.gpuaas.controlapi.grpc.CALLER
import io.github.lkhun9311.gpuaas.controlapi.grpc.DomainCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.toOffsetDateTime
import io.github.lkhun9311.gpuaas.controlapi.grpc.toStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.toTimestamp
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.GetTenantUsageRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamPosition
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamUsageRecordsRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.TenantUsage
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageServiceGrpcKt
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageSettlement
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Window
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.settledGap
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.tenantUsage
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.usageRecord
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.usageSettlement
import io.github.lkhun9311.gpuaas.controlapi.security.Access
import io.github.lkhun9311.gpuaas.controlapi.usage.InvalidPositionException
import io.github.lkhun9311.gpuaas.controlapi.usage.Settlement
import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePosition
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageRecord as LedgerRow
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageWindow
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery
import io.grpc.Status
import io.grpc.StatusException
import java.time.Duration
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.withTimeout
import org.springframework.security.core.Authentication

/**
 * The gRPC adapter for [TenantUsageQuery].
 * It answers what GET /api/v1/tenants/{t}/usage answers, and streams the rows behind it.
 */
class UsageGrpcService(
    private val usage: TenantUsageQuery,
    private val access: Access,
    private val calls: DomainCalls,
    private val maxStream: Duration,
    private val pageSize: Int = 500,
) : UsageServiceGrpcKt.UsageServiceCoroutineImplBase() {

    override suspend fun getTenantUsage(request: GetTenantUsageRequest): TenantUsage {
        val tenant = request.tenantId
        // The same check REST makes with @PreAuthorize, and before the tenant is looked up, as there.
        val caller = CALLER.get()
        requireRead(caller, tenant)
        // The same question REST's TenantAnswers asks, so both front ends give a tenant the same.
        val whole = access.readsAsThePlatform(caller)
        // Converted before the database is touched, so a malformed time costs no transaction.
        val start = request.window.fromOrNull()
        val end = request.window.toOrNull()
        val marked = calls.run { usage.markedUsage(tenant, start, end) }
        val u = marked.usage()
        return tenantUsage {
            marked.ingestedThrough()?.let { ingestedThrough = it.toTimestamp() }
            marked.settledThrough()?.let { settledThrough = it.toTimestamp() }
            settlements += marked.settlements().map { it.toProto(whole) }
            tenantId = u.tenant()
            from = u.from().toTimestamp()
            to = u.to().toTimestamp()
            requests = u.totals().requests()
            inputTokens = u.totals().inputTokens()
            outputTokens = u.totals().outputTokens()
            u.totals().costUsd()?.let { costUsd = it.toPlainString() }
        }
    }

    override fun streamUsageRecords(request: StreamUsageRecordsRequest): Flow<UsageRecord> {
        // Read while the call's context is current; the flow body runs later, inside the server's collector.
        val caller = CALLER.get()
        return records(caller, request)
    }

    /**
     * Reads a page at a time and emits as it goes, so memory stays one page however long the window.
     * The window is resolved once, so a stream whose end was "now" does not grow while it is read.
     *
     * The whole stream is bounded by [maxStream], because a caller with no deadline would otherwise hold a worker and
     * a connection for as long as the rows last.
     * Each page read gets what is left of that bound, so Postgres cancels a page that would outlive it.
     * A page that comes back after the bound is not sent, and the stream then ends DEADLINE_EXCEEDED behind the rows
     * already sent, so the caller can resume after the last row it received.
     * The coroutine timeout sits [DomainCalls.GRACE] past the bound, as in DomainCalls, so it catches only what the
     * database cannot cancel, such as a client too slow to take the rows.
     */
    private fun records(caller: Authentication?, request: StreamUsageRecordsRequest): Flow<UsageRecord> = flow {
        val started = System.nanoTime()
        val tenant = request.tenantId
        requireRead(caller, tenant)
        val whole = access.readsAsThePlatform(caller)
        val start = request.window.fromOrNull()
        val end = request.window.toOrNull()
        var after = if (request.hasAfter()) request.after.toPosition() else null
        val w = calls.run { UsageWindow.of(start, end) }
        val capMillis = maxStream.toMillis()
        fun left() = capMillis - TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - started)
        try {
            withTimeout(capMillis + DomainCalls.GRACE.toMillis()) {
                while (true) {
                    if (left() <= 0) {
                        throw streamCapReached()
                    }
                    val page = calls.run(left()) { usage.records(tenant, w, after, pageSize) }
                    if (left() <= 0) {
                        throw streamCapReached()
                    }
                    for (r in page) {
                        emit(r.toProto(whole))
                    }
                    if (page.size < pageSize) {
                        break
                    }
                    after = page.last().position()
                }
            }
        } catch (e: TimeoutCancellationException) {
            throw streamCapReached()
        }
    }

    private fun requireRead(caller: Authentication?, tenant: String) {
        if (!access.canReadUsage(caller, tenant)) {
            throw StatusException(Status.PERMISSION_DENIED.withDescription("not permitted for this caller"))
        }
    }
}

private fun streamCapReached() =
    StatusException(Status.DEADLINE_EXCEEDED.withDescription("the server's stream limit was reached; resume with after"))

private fun StreamPosition.toPosition(): UsagePosition {
    if (!hasEndedAt()) {
        throw StatusException(Status.INVALID_ARGUMENT.withDescription("after.ended_at is required when after is set"))
    }
    val at = endedAt.toOffsetDateTime("after.ended_at")
    return try {
        UsagePosition(at, entryId)
    } catch (e: InvalidPositionException) {
        // It is made outside DomainCalls, because it needs no database, so nothing else maps its refusal.
        throw StatusException(toStatus(e))
    }
}

private fun Window.fromOrNull() = if (hasFrom()) from.toOffsetDateTime("window.from") else null

private fun Window.toOrNull() = if (hasTo()) to.toOffsetDateTime("window.to") else null

/** @param whole false for a tenant's own caller, whose gap is still named as the subject but without its origin */
private fun Settlement.toProto(whole: Boolean): UsageSettlement {
    val s = this
    return usageSettlement {
        s.gapKey()?.let {
            gap = settledGap {
                if (whole) {
                    source = s.source()
                    key = it
                }
            }
        }
        s.uncountedRequests()?.let { uncountedRequests = it }
        adjustment = s.adjustment().toPlainString()
        unit = s.unit()
        if (whole) {
            id = s.id()
            reason = s.reason()
        }
        settledAt = s.settledAt().toTimestamp()
    }
}

/** @param whole false for a tenant's own caller, which is not told the gateway's name */
private fun LedgerRow.toProto(whole: Boolean): UsageRecord {
    val r = this
    return usageRecord {
        entryId = r.entryId()
        if (whole) {
            source = r.source()
        }
        requestId = r.requestId()
        model = r.model()
        status = r.status()
        outcome = r.outcome()
        accuracy = r.accuracy()
        inputTokens = r.inputTokens()
        outputTokens = r.outputTokens()
        r.costUsd()?.let { costUsd = it.toPlainString() }
        startedAt = r.startedAt().toTimestamp()
        endedAt = r.endedAt().toTimestamp()
        traceId = r.traceId()
    }
}
