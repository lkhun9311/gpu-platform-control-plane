package io.github.lkhun9311.gpuaas.controlapi.usage.grpc

import io.github.lkhun9311.gpuaas.controlapi.grpc.CALLER
import io.github.lkhun9311.gpuaas.controlapi.grpc.DomainCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.toOffsetDateTime
import io.github.lkhun9311.gpuaas.controlapi.grpc.toTimestamp
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.GetTenantUsageRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamUsageRecordsRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.TenantUsage
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageServiceGrpcKt
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Window
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.tenantUsage
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.usageRecord
import io.github.lkhun9311.gpuaas.controlapi.security.Access
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageRecord as LedgerRow
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageWindow
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery
import io.grpc.Status
import io.grpc.StatusException
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.flow
import org.springframework.security.core.Authentication

/**
 * The gRPC adapter for [TenantUsageQuery].
 * It answers what GET /api/v1/tenants/{t}/usage answers, and streams the rows behind it.
 */
class UsageGrpcService(
    private val usage: TenantUsageQuery,
    private val access: Access,
    private val calls: DomainCalls,
    private val pageSize: Int = 500,
) : UsageServiceGrpcKt.UsageServiceCoroutineImplBase() {

    override suspend fun getTenantUsage(request: GetTenantUsageRequest): TenantUsage {
        val tenant = request.tenantId
        // The same check REST makes with @PreAuthorize, and before the tenant is looked up, as there.
        requireRead(CALLER.get(), tenant)
        // Converted before the database is touched, so a malformed time costs no transaction.
        val start = request.window.fromOrNull()
        val end = request.window.toOrNull()
        val u = calls.run { usage.usage(tenant, start, end) }
        return tenantUsage {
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
     * Each page read is capped on its own; a stream with no deadline ends when the client cancels it or the rows end.
     */
    private fun records(caller: Authentication?, request: StreamUsageRecordsRequest): Flow<UsageRecord> = flow {
        val tenant = request.tenantId
        requireRead(caller, tenant)
        val start = request.window.fromOrNull()
        val end = request.window.toOrNull()
        val w = calls.run { UsageWindow.of(start, end) }
        var after: LedgerRow? = null
        while (true) {
            val page = calls.run { usage.records(tenant, w, after, pageSize) }
            for (r in page) {
                emit(r.toProto())
            }
            if (page.size < pageSize) {
                break
            }
            after = page.last()
        }
    }

    private fun requireRead(caller: Authentication?, tenant: String) {
        if (!access.canRead(caller, tenant)) {
            throw StatusException(Status.PERMISSION_DENIED.withDescription("not permitted for this caller"))
        }
    }
}

private fun Window.fromOrNull() = if (hasFrom()) from.toOffsetDateTime("window.from") else null

private fun Window.toOrNull() = if (hasTo()) to.toOffsetDateTime("window.to") else null

private fun LedgerRow.toProto(): UsageRecord {
    val r = this
    return usageRecord {
        entryId = r.entryId()
        source = r.source()
        requestId = r.requestId()
        model = r.model()
        status = r.status()
        outcome = r.outcome()
        inputTokens = r.inputTokens()
        outputTokens = r.outputTokens()
        r.costUsd()?.let { costUsd = it.toPlainString() }
        startedAt = r.startedAt().toTimestamp()
        endedAt = r.endedAt().toTimestamp()
    }
}
