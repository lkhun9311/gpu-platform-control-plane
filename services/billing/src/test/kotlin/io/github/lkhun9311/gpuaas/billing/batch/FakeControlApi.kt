package io.github.lkhun9311.gpuaas.billing.batch

import com.google.protobuf.Timestamp
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.GetTenantUsageRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamUsageRecordsRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.TenantUsage
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageServiceGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageSettlement
import io.grpc.ManagedChannel
import io.grpc.Metadata
import io.grpc.Server
import io.grpc.ServerCall
import io.grpc.ServerCallHandler
import io.grpc.ServerInterceptor
import io.grpc.ServerInterceptors
import io.grpc.Status
import io.grpc.inprocess.InProcessChannelBuilder
import io.grpc.inprocess.InProcessServerBuilder
import io.grpc.stub.ServerCallStreamObserver
import io.grpc.stub.StreamObserver
import java.time.Instant
import java.util.Base64
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicInteger
import org.springframework.boot.test.context.TestConfiguration
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Primary

/**
 * The control API's UsageService as billing sees it, served in-process from rows a test sets.
 * It answers as the real one does: rows of [from, to) ordered by (ended_at, entry_id), totals over the same rows.
 * A stream given `after` sends only the rows after that position in the same order, as the real one does.
 * Faults are injected per call: an error after N rows, a stall after N rows, a skew of the reported totals, and a
 * completeness mark that has not reached the window's end.
 */
class FakeControlApi : UsageServiceGrpc.UsageServiceImplBase() {
    private val rows = ConcurrentHashMap<String, List<UsageRecord>>()

    @Volatile var failAfter: Int? = null

    @Volatile var stallAfter: Int? = null

    @Volatile var inputTokensSkew: Long = 0

    /** What GetTenantUsage reports as ingested_through; null leaves it unset, as a control API that cannot say would. */
    @Volatile var ingestedThrough: Instant? = CAUGHT_UP

    /** What GetTenantUsage reports as settled_through and its settlements. */
    @Volatile var settledThrough: Instant? = null

    @Volatile var settlements: List<UsageSettlement> = emptyList()

    /** Runs after GetTenantUsage has read its rows and before it answers, as another run between the two would. */
    @Volatile var onTotals: (() -> Unit)? = null

    val streamsOpened = AtomicInteger()
    val rowsSent = AtomicInteger()

    fun set(tenant: String, records: List<UsageRecord>) {
        rows[tenant] = records
    }

    fun reset() {
        failAfter = null
        stallAfter = null
        inputTokensSkew = 0
        ingestedThrough = CAUGHT_UP
        settledThrough = null
        settlements = emptyList()
        onTotals = null
        streamsOpened.set(0)
        rowsSent.set(0)
    }

    private fun inWindow(tenant: String, from: Timestamp, to: Timestamp): List<UsageRecord> {
        val f = from.instant()
        val t = to.instant()
        return rows[tenant].orEmpty()
            .filter { !it.endedAt.instant().isBefore(f) && it.endedAt.instant().isBefore(t) }
            .sortedWith(compareBy<UsageRecord> { it.endedAt.instant() }.thenBy { it.entryId })
    }

    override fun streamUsageRecords(request: StreamUsageRecordsRequest, out: StreamObserver<UsageRecord>) {
        streamsOpened.incrementAndGet()
        val call = out as ServerCallStreamObserver<UsageRecord>
        var rows = inWindow(request.tenantId, request.window.from, request.window.to)
        if (request.hasAfter()) {
            val at = request.after.endedAt.instant()
            val id = request.after.entryId
            rows = rows.filter { it.endedAt.instant().isAfter(at) || it.endedAt.instant() == at && it.entryId > id }
        }
        for ((i, r) in rows.withIndex()) {
            if (failAfter == i) {
                out.onError(Status.UNAVAILABLE.withDescription("injected failure after $i rows").asRuntimeException())
                return
            }
            if (stallAfter == i) {
                // Holds the stream open without sending, until the client's deadline cancels it.
                while (!call.isCancelled) {
                    Thread.sleep(20)
                }
                return
            }
            out.onNext(r)
            rowsSent.incrementAndGet()
        }
        out.onCompleted()
    }

    override fun getTenantUsage(request: GetTenantUsageRequest, out: StreamObserver<TenantUsage>) {
        val rs = inWindow(request.tenantId, request.window.from, request.window.to)
        onTotals?.invoke()
        out.onNext(
            TenantUsage.newBuilder()
                .setTenantId(request.tenantId)
                .setFrom(request.window.from)
                .setTo(request.window.to)
                .setRequests(rs.size.toLong())
                .setInputTokens(rs.sumOf { it.inputTokens } + inputTokensSkew)
                .setOutputTokens(rs.sumOf { it.outputTokens })
                .apply { this@FakeControlApi.ingestedThrough?.let { setIngestedThrough(ts(it)) } }
                .apply { this@FakeControlApi.settledThrough?.let { setSettledThrough(ts(it)) } }
                .addAllSettlements(settlements)
                .build(),
        )
        out.onCompleted()
    }

    companion object {
        const val USER = "billing"
        const val PASSWORD = "billing-pw"

        /** Far past any test window, so a test that is not about completeness always finds the ledger complete. */
        val CAUGHT_UP: Instant = Instant.parse("9999-01-01T00:00:00Z")

        fun Timestamp.instant(): Instant = Instant.ofEpochSecond(seconds, nanos.toLong())

        fun ts(i: Instant): Timestamp = Timestamp.newBuilder().setSeconds(i.epochSecond).setNanos(i.nano).build()
    }
}

/** Refuses a call without the credential billing is configured with, as the control API's interceptor would. */
class RequireCredential(
    @Volatile var expected: String =
        "Basic " + Base64.getEncoder().encodeToString("${FakeControlApi.USER}:${FakeControlApi.PASSWORD}".toByteArray()),
) : ServerInterceptor {

    override fun <Q, R> interceptCall(call: ServerCall<Q, R>, headers: Metadata, next: ServerCallHandler<Q, R>): ServerCall.Listener<Q> {
        val sent = headers.get(Metadata.Key.of("authorization", Metadata.ASCII_STRING_MARSHALLER))
        if (sent != expected) {
            call.close(Status.UNAUTHENTICATED.withDescription("credentials required"), Metadata())
            return object : ServerCall.Listener<Q>() {}
        }
        return next.startCall(call, headers)
    }
}

@TestConfiguration(proxyBeanMethods = false)
class FakeControlApiConfig {
    private val name = InProcessServerBuilder.generateName()

    @Bean
    fun fakeControlApi() = FakeControlApi()

    @Bean(destroyMethod = "shutdownNow")
    fun fakeControlApiServer(fake: FakeControlApi): Server =
        InProcessServerBuilder.forName(name).addService(ServerInterceptors.intercept(fake, RequireCredential())).build().start()

    /** Replaces the production channel, so ControlApiUsage, its credentials and its deadlines are the real ones. */
    @Bean(destroyMethod = "shutdownNow")
    @Primary
    fun inProcessChannel(@Suppress("UNUSED_PARAMETER") server: Server): ManagedChannel = InProcessChannelBuilder.forName(name).build()
}
