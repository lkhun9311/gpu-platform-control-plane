package io.github.lkhun9311.gpuaas.billing.controlapi

import com.google.protobuf.Timestamp
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.rating.GapRef
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.MeteredRow
import io.github.lkhun9311.gpuaas.billing.rating.Settlement
import io.github.lkhun9311.gpuaas.billing.rating.UsageTotals
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.GetTenantUsageRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamPosition
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamUsageRecordsRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageServiceGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageSettlement
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Window
import io.grpc.Channel
import io.grpc.ClientInterceptors
import io.grpc.Context
import io.grpc.Grpc
import io.grpc.InsecureChannelCredentials
import io.grpc.ManagedChannel
import io.grpc.Metadata
import io.grpc.TlsChannelCredentials
import io.grpc.stub.MetadataUtils
import java.io.File
import java.math.BigDecimal
import java.security.cert.CertificateFactory
import java.time.Instant
import java.util.Base64
import java.util.concurrent.TimeUnit
import org.slf4j.LoggerFactory
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Configuration
import org.springframework.stereotype.Component

@Configuration
class ControlApiChannelConfig {

    private val log = LoggerFactory.getLogger(javaClass)

    /**
     * TLS that verifies the control API's chain and that its certificate names the target's host.
     * The channel connects lazily, so a context that never rates never dials.
     */
    @Bean(destroyMethod = "shutdownNow")
    fun controlApiChannel(props: BillingProperties): ManagedChannel {
        val api = props.controlApi
        // One of the two would silently lose, and the loser could be the encryption.
        require(!api.plaintext || api.caFile.isBlank()) {
            "billing.control-api.plaintext is on and ca-file names ${api.caFile}; set one of them"
        }
        val credentials = if (api.plaintext) {
            log.warn("the control API at {} is called in plaintext, for local development", api.target)
            InsecureChannelCredentials.create()
        } else {
            // Said here, because a missing CA would otherwise surface as an UNAVAILABLE at the first call of a nightly run.
            require(api.caFile.isNotBlank()) {
                "billing calls the control API over TLS and has no CA to verify it with: set billing.control-api.ca-file " +
                    "(BILLING_CONTROL_API_CA_FILE), or billing.control-api.plaintext=true for local development"
            }
            // Said here for the same reason: over TLS the control API takes a signed token and no password.
            require(api.tokenFile.isNotBlank()) {
                "billing calls the control API over TLS with a signed token and has none: set billing.control-api.token-file " +
                    "(BILLING_CONTROL_API_TOKEN_FILE), or billing.control-api.plaintext=true for local development"
            }
            val ca = File(api.caFile)
            check(ca.inputStream().use { CertificateFactory.getInstance("X.509").generateCertificates(it) }.isNotEmpty()) {
                "billing.control-api.ca-file ${api.caFile} holds no certificate"
            }
            TlsChannelCredentials.newBuilder().trustManager(ca).build()
        }
        return Grpc.newChannelBuilder(api.target, credentials).build()
    }
}

/** A row's place in the stream's order, as the control API's StreamPosition carries it. */
data class RowPosition(val endedAt: Instant, val entryId: String)

/**
 * The ledger's totals for a window and the control API's completeness mark.
 *
 * @param ingestedThrough rows that ended before this are all in the ledger; null when the control API cannot say
 * @param settledThrough the same time if the gaps that [settlements] name are accepted, which proves nothing about them
 */
data class MeteredTotals(
    val totals: UsageTotals,
    val ingestedThrough: Instant?,
    val settledThrough: Instant? = null,
    val settlements: List<Settlement> = emptyList(),
)

/** An open StreamUsageRecords call; closing it cancels the call, so an abandoned read stops the server's paging. */
class RowStream internal constructor(private val context: Context.CancellableContext, private val rows: Iterator<UsageRecord>) :
    Iterator<MeteredRow>, AutoCloseable {
    override fun hasNext(): Boolean = rows.hasNext()

    override fun next(): MeteredRow = rows.next().toRow()

    override fun close() {
        context.cancel(null)
    }
}

/**
 * Billing's only view of the control API: its usage over gRPC, with billing's token and a deadline on every call.
 * It never opens the control API's database.
 */
@Component
class ControlApiUsage(private val channel: ManagedChannel, private val props: BillingProperties) {

    /** The channel with this call's credential, read anew because the kubelet replaces the token before it expires. */
    private fun authed(): Channel = ClientInterceptors.intercept(
        channel,
        MetadataUtils.newAttachHeadersInterceptor(Metadata().apply { put(AUTHORIZATION, credential(props.controlApi)) }),
    )

    private fun credential(api: BillingProperties.ControlApi): String = if (api.tokenFile.isNotBlank()) {
        "Bearer " + File(api.tokenFile).readText().trim()
    } else {
        "Basic " + Base64.getEncoder().encodeToString("${api.user}:${api.password}".toByteArray())
    }

    /**
     * The ledger's own totals for the window, the figure an invoice must reconcile to, with how far the ledger is
     * complete.
     */
    fun totals(key: InvoiceKey): MeteredTotals {
        val u = UsageServiceGrpc.newBlockingStub(authed())
            .withDeadlineAfter(props.controlApi.callDeadline.toMillis(), TimeUnit.MILLISECONDS)
            .getTenantUsage(GetTenantUsageRequest.newBuilder().setTenantId(key.tenant).setWindow(window(key)).build())
        check(u.tenantId == key.tenant) { "asked for ${key.tenant}, answered for ${u.tenantId}" }
        // The control API defaults an unset bound; both are set here, so a differing echo means another window was read.
        check(u.from.toInstant() == key.from && u.to.toInstant() == key.to) { "the control API totalled another window than $key" }
        return MeteredTotals(
            UsageTotals(u.requests, u.inputTokens, u.outputTokens),
            if (u.hasIngestedThrough()) u.ingestedThrough.toInstant() else null,
            if (u.hasSettledThrough()) u.settledThrough.toInstant() else null,
            u.settlementsList.map { it.toSettlement() },
        )
    }

    /**
     * Opens the window's rows, in the server's (ended_at, entry_id) order.
     * The deadline covers the whole stream, so a stalled server fails the read instead of holding the step forever.
     *
     * @param after the last row already kept, so the server sends only the rows after it; null for the whole window
     */
    fun open(key: InvoiceKey, after: RowPosition? = null): RowStream {
        val request = StreamUsageRecordsRequest.newBuilder().setTenantId(key.tenant).setWindow(window(key))
        after?.let {
            request.setAfter(StreamPosition.newBuilder().setEndedAt(it.endedAt.toTimestamp()).setEntryId(it.entryId))
        }
        val ctx = Context.current().withCancellation()
        val rows = ctx.call {
            UsageServiceGrpc.newBlockingStub(authed())
                .withDeadlineAfter(props.controlApi.streamDeadline.toMillis(), TimeUnit.MILLISECONDS)
                .streamUsageRecords(request.build())
        }
        return RowStream(ctx, rows)
    }

    private fun window(key: InvoiceKey) = Window.newBuilder().setFrom(key.from.toTimestamp()).setTo(key.to.toTimestamp()).build()

    companion object {
        val AUTHORIZATION: Metadata.Key<String> = Metadata.Key.of("authorization", Metadata.ASCII_STRING_MARSHALLER)
    }
}

private fun Instant.toTimestamp(): Timestamp = Timestamp.newBuilder().setSeconds(epochSecond).setNanos(nano).build()

private fun Timestamp.toInstant(): Instant = Instant.ofEpochSecond(seconds, nanos.toLong())

private fun UsageSettlement.toSettlement(): Settlement {
    // A unit or a subject this build does not know would be read as dollars, or as nothing at all.
    check(unit == "USD") { "settlement $id is in $unit, which billing cannot apply" }
    check(hasGap() || hasUncountedRequests()) { "settlement $id is about something this build of billing does not know" }
    val amount = BigDecimal(adjustment)
    check(amount.signum() >= 0) { "settlement $id takes $adjustment off, and billing makes no refund" }
    return Settlement(
        id = id,
        gap = if (hasGap()) GapRef(gap.source, gap.key) else null,
        uncountedRequests = if (hasUncountedRequests()) uncountedRequests else null,
        adjustmentUsd = amount,
        reason = reason,
        settledAt = settledAt.toInstant(),
    )
}

private fun UsageRecord.toRow() = MeteredRow(
    entryId = entryId,
    model = model,
    inputTokens = inputTokens,
    outputTokens = outputTokens,
    endedAt = endedAt.toInstant(),
    outcome = outcome,
    // A control API older than the accuracy field sends nothing, which must read as no count rather than as exact.
    accuracy = accuracy.ifEmpty { null },
)
