package io.github.lkhun9311.gpuaas.billing.batch

import com.google.protobuf.Timestamp
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.GetTenantUsageRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamUsageRecordsRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.TenantUsage
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageServiceGrpc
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
 * Faults are injected per call: an error after N rows, a stall after N rows, and a skew of the reported totals.
 */
class FakeControlApi : UsageServiceGrpc.UsageServiceImplBase() {
    private val rows = ConcurrentHashMap<String, List<UsageRecord>>()

    @Volatile var failAfter: Int? = null

    @Volatile var stallAfter: Int? = null

    @Volatile var inputTokensSkew: Long = 0

    val streamsOpened = AtomicInteger()
    val rowsSent = AtomicInteger()

    fun set(tenant: String, records: List<UsageRecord>) {
        rows[tenant] = records
    }

    fun reset() {
        failAfter = null
        stallAfter = null
        inputTokensSkew = 0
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
        for ((i, r) in inWindow(request.tenantId, request.window.from, request.window.to).withIndex()) {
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
        out.onNext(
            TenantUsage.newBuilder()
                .setTenantId(request.tenantId)
                .setFrom(request.window.from)
                .setTo(request.window.to)
                .setRequests(rs.size.toLong())
                .setInputTokens(rs.sumOf { it.inputTokens } + inputTokensSkew)
                .setOutputTokens(rs.sumOf { it.outputTokens })
                .build(),
        )
        out.onCompleted()
    }

    companion object {
        const val USER = "billing"
        const val PASSWORD = "billing-pw"

        fun Timestamp.instant(): Instant = Instant.ofEpochSecond(seconds, nanos.toLong())

        fun ts(i: Instant): Timestamp = Timestamp.newBuilder().setSeconds(i.epochSecond).setNanos(i.nano).build()
    }
}

/** Refuses a call without billing's Basic credentials, as the control API's interceptor would. */
class RequireBasic : ServerInterceptor {
    private val expected = "Basic " + Base64.getEncoder().encodeToString("${FakeControlApi.USER}:${FakeControlApi.PASSWORD}".toByteArray())

    override fun <Q, R> interceptCall(call: ServerCall<Q, R>, headers: Metadata, next: ServerCallHandler<Q, R>): ServerCall.Listener<Q> {
        if (headers.get(Metadata.Key.of("authorization", Metadata.ASCII_STRING_MARSHALLER)) != expected) {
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
        InProcessServerBuilder.forName(name).addService(ServerInterceptors.intercept(fake, RequireBasic())).build().start()

    /** Replaces the production channel, so ControlApiUsage, its credentials and its deadlines are the real ones. */
    @Bean(destroyMethod = "shutdownNow")
    @Primary
    fun inProcessChannel(@Suppress("UNUSED_PARAMETER") server: Server): ManagedChannel = InProcessChannelBuilder.forName(name).build()
}
