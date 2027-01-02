package io.github.lkhun9311.gpuaas.billing.web

import io.github.lkhun9311.gpuaas.billing.fx.FxRates
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.GapRef
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import java.time.Instant
import java.time.format.DateTimeParseException
import org.springframework.http.HttpStatus
import org.springframework.security.core.Authentication
import org.springframework.transaction.annotation.Isolation
import org.springframework.transaction.annotation.Transactional
import org.springframework.web.bind.annotation.GetMapping
import org.springframework.web.bind.annotation.PathVariable
import org.springframework.web.bind.annotation.RequestParam
import org.springframework.web.bind.annotation.RestController
import org.springframework.web.server.ResponseStatusException

/** Money is a decimal string in every response, because a JSON number is a double to most clients. */
data class InvoiceView(
    val tenant: String,
    val windowFrom: String,
    val windowTo: String,
    val priceVersion: Long,
    val status: String,
    val final: Boolean,
    val requests: Long?,
    val inputTokens: Long?,
    val outputTokens: Long?,
    val amountUsdExact: String?,
    val totalUsd: String?,
    val totalKrw: String?,
    val fx: FxView?,
    val vatIncluded: Boolean = false,
    val byModel: List<ModelView>,
    val byAccuracy: List<AccuracyView>,
    val settlements: List<Decision>,
    val gpu: GpuView?,
)

/**
 * The invoice's GPU time, a part of its own beside the token lines; null when GPU time was not rated for it.
 * Null is not zero: a window that was rated and held no GPU has a view with zero seconds.
 * Its amount is part of amountUsdExact, which is the sum of byModel, of this and of the settlements.
 * gpuSeconds is exact, GPU-nanoseconds written as a decimal.
 */
data class GpuView(
    val gpuClass: String,
    /** The version the GPU figures were rated at; another one than the invoice's means they are to be rated again. */
    val priceVersion: Long,
    val lines: Long,
    val gpuSeconds: String,
    val amountUsdExact: String,
    val byEvidence: List<GpuEvidenceView>,
)

/** The GPU lines of one kind of evidence for when the pod stopped holding its GPUs. */
data class GpuEvidenceView(val evidence: String, val lines: Long, val gpuSeconds: String, val amountUsdExact: String)

/** A decision in what the reader may see of it, so a field added to one kind reaches no reader of the other. */
sealed interface Decision

/** What a tenant's own people get: that something was decided for this window and what it added to the bill. */
data class TenantSettlementView(val uncountedRequests: Long?, val adjustmentUsd: String, val settledAt: String) : Decision

/**
 * A decision a SETTLED invoice relies on, on a gap in the ledger or on requests without an engine count.
 * Its adjustment is part of amountUsdExact and of no line, so amountUsdExact is the sum of byModel and of these.
 */
data class SettlementView(
    val id: Long,
    val gap: GapRef?,
    val uncountedRequests: Long?,
    val adjustmentUsd: String,
    val reason: String,
    val settledAt: String,
) : Decision

data class FxView(val rateDate: String, val version: Int, val krwPerUsd: String, val source: String, val sourceDate: String)

data class ModelView(val model: String, val lines: Long, val inputTokens: Long, val outputTokens: Long, val amountUsdExact: String)

/**
 * The lines of one accuracy, so the amount priced from a lower bound (engine_partial) and the requests left unpriced
 * (unknown, on a refused or failed request) are visible beside the total; null accuracy is a line that came without one.
 */
data class AccuracyView(val accuracy: String?, val lines: Long, val inputTokens: Long, val outputTokens: Long, val amountUsdExact: String)

/** One ledger entry's line and the invoice it is in, either null when billing has none. */
data class EntryView(val tenant: String, val entryId: String, val invoice: InvoiceRef?, val line: LineView?)

data class InvoiceRef(val windowFrom: String, val windowTo: String, val status: String, val final: Boolean)

data class LineView(val outcome: String, val accuracy: String?, val inputTokens: Long, val outputTokens: Long, val amountUsdExact: String)

/** The windows a tenant has an invoice for, newest first; truncated says that older ones were left out. */
data class WindowsView(val tenant: String, val truncated: Boolean, val windows: List<WindowView>)

data class WindowView(
    val windowFrom: String,
    val windowTo: String,
    val status: String,
    val final: Boolean,
    val totalUsd: String?,
    val totalKrw: String?,
)

/**
 * The sum of totalUsd over the final invoices whose window is wholly in the period.
 * chargedUsd is null without such an invoice, because nothing charged yet is not the same as a charge of zero.
 * notCounted is how many invoices touch the period and are not in the sum, and through is where the last one in it ends.
 */
data class ChargedView(
    val tenant: String,
    val from: String,
    val to: String,
    val chargedUsd: String?,
    val invoices: Long,
    val notCounted: Long,
    val through: String?,
)

/** How many windows one answer lists; a setting, not a measurement. */
const val MAX_WINDOWS = 200

/** Decimal places from nanoseconds to seconds. */
private const val NANOS_SCALE = 9

private const val NANOS_IN_MICRO = 1000

/** Read-only: invoices are written by rateUsageJob alone. */
@RestController
class InvoiceController(private val store: InvoiceStore, private val fx: FxRates, private val access: Access) {

    /**
     * The answer is put together from several queries, and a rating run can commit between any two of them.
     * They therefore read one snapshot, which Postgres gives at REPEATABLE READ and not at its default isolation.
     *
     * @param window the ISO-8601 interval `<from>/<to>`, both instants, as the job was run with
     */
    @Transactional(readOnly = true, isolation = Isolation.REPEATABLE_READ)
    @GetMapping("/invoices/{tenant}")
    fun invoice(@PathVariable tenant: String, @RequestParam window: String, auth: Authentication?): InvoiceView {
        if (!access.canRead(auth, tenant)) {
            throw ResponseStatusException(HttpStatus.FORBIDDEN)
        }
        val key = parse(tenant, window)
        val inv = store.find(key) ?: throw ResponseStatusException(HttpStatus.NOT_FOUND, "no invoice for $tenant over $window")
        val whole = access.readsAsThePlatform(auth)
        val rate = inv.fxRateId?.let(fx::byId)
        return InvoiceView(
            tenant = tenant,
            windowFrom = key.from.toString(),
            windowTo = key.to.toString(),
            priceVersion = inv.priceVersion,
            status = inv.status.name,
            final = inv.final,
            requests = inv.totals?.requests,
            inputTokens = inv.totals?.inputTokens,
            outputTokens = inv.totals?.outputTokens,
            amountUsdExact = inv.amountUsdExact?.toPlainString(),
            totalUsd = inv.totalUsd?.toPlainString(),
            totalKrw = inv.totalKrw?.toPlainString(),
            fx = rate?.let { FxView(it.rateDate.toString(), it.version, it.krwPerUsd.toPlainString(), it.source, it.sourceDate.toString()) },
            byModel = store.subtotals(key).map {
                ModelView(it.model, it.lines, it.inputTokens, it.outputTokens, it.usd.toPlainString())
            },
            byAccuracy = store.accuracySubtotals(key).map {
                AccuracyView(it.accuracy, it.lines, it.inputTokens, it.outputTokens, it.usd.toPlainString())
            },
            settlements = store.settlements(key).map {
                val usd = it.adjustmentUsd.toPlainString()
                if (whole) {
                    SettlementView(it.id, it.gap, it.uncountedRequests, usd, it.reason, it.settledAt.toString())
                } else {
                    TenantSettlementView(it.uncountedRequests, usd, it.settledAt.toString())
                }
            },
            gpu = store.gpuRating(key)?.let { rated ->
                GpuView(
                    rated.gpuClass,
                    rated.priceVersion,
                    rated.lines,
                    seconds(java.math.BigInteger.valueOf(rated.gpuNanos)),
                    rated.usdExact.toPlainString(),
                    store.gpuEvidenceSubtotals(key).map { GpuEvidenceView(it.evidence, it.lines, seconds(it.gpuNanos), it.usd.toPlainString()) },
                )
            },
        )
    }

    /**
     * Which windows have an invoice, because [invoice] finds one only by its exact window.
     * It has no parameter and refuses one, so nobody takes the whole list for a filtered one.
     */
    @GetMapping("/invoices/{tenant}/windows")
    fun windows(@PathVariable tenant: String, @RequestParam params: Map<String, String>, auth: Authentication?): WindowsView {
        if (!access.canRead(auth, tenant)) {
            throw ResponseStatusException(HttpStatus.FORBIDDEN)
        }
        if (params.isNotEmpty()) {
            throw ResponseStatusException(HttpStatus.BAD_REQUEST, "this read takes no parameters")
        }
        // One more than is shown tells a full answer from a cut one.
        val found = store.newest(tenant, MAX_WINDOWS + 1)
        return WindowsView(
            tenant = tenant,
            truncated = found.size > MAX_WINDOWS,
            windows = found.take(MAX_WINDOWS).map {
                WindowView(
                    windowFrom = it.invoice.from.toString(),
                    windowTo = it.invoice.to.toString(),
                    status = it.invoice.status.name,
                    final = it.invoice.final,
                    totalUsd = it.totalUsd?.toPlainString(),
                    totalKrw = it.totalKrw?.toPlainString(),
                )
            },
        )
    }

    /** What the tenant's invoices of a period come to, added up here so that no reader adds money up by itself. */
    @GetMapping("/invoices/{tenant}/charged")
    fun charged(@PathVariable tenant: String, @RequestParam from: Instant, @RequestParam to: Instant, auth: Authentication?): ChargedView {
        if (!access.canRead(auth, tenant)) {
            throw ResponseStatusException(HttpStatus.FORBIDDEN)
        }
        periodProblem(from, to)?.let { throw ResponseStatusException(HttpStatus.BAD_REQUEST, it) }
        val sum = store.charged(tenant, from, to)
        return ChargedView(
            tenant, from.toString(), to.toString(), sum.usd?.toPlainString(), sum.invoices, sum.notCounted, sum.through?.toString(),
        )
    }

    /**
     * What billing holds for one ledger entry.
     * An absent line is an answer and not a 404, so a caller can tell it from a route or a tenant it got wrong.
     *
     * @param endedAt when the entry ended, if the caller knows; it finds the invoice an entry without a line belongs to
     */
    @GetMapping("/invoices/{tenant}/entries/{entryId}")
    fun entry(@PathVariable tenant: String, @PathVariable entryId: String, @RequestParam(required = false) endedAt: Instant?, auth: Authentication?): EntryView {
        if (!access.canRead(auth, tenant)) {
            throw ResponseStatusException(HttpStatus.FORBIDDEN)
        }
        val line = store.lineOf(tenant, entryId)
        val inv = line?.invoice ?: endedAt?.let { store.covering(tenant, it) }
        return EntryView(
            tenant = tenant,
            entryId = entryId,
            invoice = inv?.let { InvoiceRef(it.from.toString(), it.to.toString(), it.status.name, it.final) },
            line = line?.let { LineView(it.outcome, it.accuracy, it.inputTokens, it.outputTokens, it.usd.toPlainString()) },
        )
    }

    /** GPU-nanoseconds as GPU-seconds, exact: the point is moved and nothing is rounded. */
    private fun seconds(gpuNanos: java.math.BigInteger): String =
        java.math.BigDecimal(gpuNanos, NANOS_SCALE).stripTrailingZeros().toPlainString()

    private fun parse(tenant: String, window: String): InvoiceKey {
        val parts = window.split('/')
        if (parts.size != 2) {
            throw ResponseStatusException(HttpStatus.BAD_REQUEST, "window is <from>/<to>")
        }
        return try {
            InvoiceKey(tenant, Instant.parse(parts[0]), Instant.parse(parts[1]))
        } catch (e: DateTimeParseException) {
            throw ResponseStatusException(HttpStatus.BAD_REQUEST, "window bounds are ISO-8601 instants")
        } catch (e: IllegalArgumentException) {
            throw ResponseStatusException(HttpStatus.BAD_REQUEST, e.message)
        }
    }
}

private fun periodProblem(from: Instant, to: Instant): String? = when {
    from >= to -> "from is before to"
    // The database rounds to the microsecond, so a finer bound would be another period's.
    from.nano % NANOS_IN_MICRO != 0 || to.nano % NANOS_IN_MICRO != 0 -> "from and to are in whole microseconds"
    else -> null
}
