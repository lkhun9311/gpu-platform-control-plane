package io.github.lkhun9311.gpuaas.billing.rating

import java.math.BigDecimal
import java.time.Instant
import org.slf4j.LoggerFactory

/**
 * One metered row as the control API's ledger holds it: what happened, with no price attached.
 *
 * @param outcome the gateway's outcome (internal/usage/store.go): completed, cut_short, incomplete, failed or refused
 * @param accuracy how the gateway's meter knew the tokens, one of [Accuracies.ALL]; null when the control API sent
 *     none, which is never read as exact
 */
data class MeteredRow(
    val entryId: String,
    val model: String,
    val inputTokens: Long,
    val outputTokens: Long,
    val endedAt: Instant,
    val outcome: String,
    val accuracy: String?,
)

/** The gateway's outcome names, as internal/usage/store.go defines them and the ledger stores them. */
object Outcomes {
    /** A request the gateway answered itself (bad key, quota, unknown model) without handing it to a backend. */
    const val REFUSED = "refused"
    const val FAILED = "failed"
    val ALL = setOf("completed", "cut_short", "incomplete", FAILED, REFUSED)
}

/**
 * The gateway's accuracy names (internal/usage/store.go), and what each lets an invoice say.
 * The separation follows docs/superpowers/specs/2026-12-10-usage-invoice-reconciliation.md.
 */
object Accuracies {
    /** The engine's usage object on a response that ended properly: an exact count. */
    const val ENGINE_FINAL = "engine_final"

    /** The last running count of a stream cut short: priced, but a lower bound of what was served. */
    const val ENGINE_PARTIAL = "engine_partial"

    /** Content events only, no token count: never priced. */
    const val ESTIMATED = "estimated"

    /** Nothing the meter could read, every refused request included: never priced. */
    const val UNKNOWN = "unknown"
    val ALL = setOf(ENGINE_FINAL, ENGINE_PARTIAL, ESTIMATED, UNKNOWN)
    val ENGINE = setOf(ENGINE_FINAL, ENGINE_PARTIAL)
}

/** The price of one model in one price table version, in USD per million tokens. */
data class TokenPrice(val model: String, val inputUsdPerMillion: BigDecimal, val outputUsdPerMillion: BigDecimal) {
    init {
        Money.requirePrice(inputUsdPerMillion)
        Money.requirePrice(outputUsdPerMillion)
    }
}

/** A metered row with its price applied: one invoice line. */
data class RatedLine(
    val entryId: String,
    val model: String,
    val inputTokens: Long,
    val outputTokens: Long,
    val inputUsd: BigDecimal,
    val outputUsd: BigDecimal,
    val endedAt: Instant,
    val outcome: String,
    val accuracy: String?,
) {
    val amountUsd: BigDecimal get() = inputUsd + outputUsd
}

/** A row whose model the price table does not list. */
class UnpricedModelException(model: String, version: Long) :
    RuntimeException("price table version $version has no price for model $model")

/**
 * Applies one price table version to metered rows.
 * A model the table does not list is refused rather than rated at zero, because a zero line is a plausible wrong number.
 * The one exception is a refused request: it never reached a backend, so it carries no tokens and its model may be
 * empty or one no backend serves.
 * It becomes a zero-cost line that keeps its outcome, so the line count still equals the ledger's request count.
 * Every other outcome reached a backend and is priced strictly, even with zero tokens, because its model was routable.
 *
 * Only an engine count is priced: an engine_partial row is priced as the lower bound it is, and keeps that accuracy on
 * its line.
 * An estimated or unknown row carries no token count, so it becomes a zero line that keeps its accuracy, and
 * [needsEngineCount] decides whether the invoice may still be finalized with it.
 * A row with no accuracy, from a control API older than the field, becomes the same provisional zero line.
 */
class TokenRater(
    private val version: Long,
    prices: Collection<TokenPrice>,
    private val onZeroed: (reason: String) -> Unit = {},
) {
    private val byModel = prices.associateBy { it.model }

    init {
        require(byModel.size == prices.size) { "price table version $version lists a model twice" }
    }

    fun rate(row: MeteredRow): RatedLine {
        require(row.outcome in Outcomes.ALL) { "row ${row.entryId} has outcome '${row.outcome}', which the ledger never records" }
        require(row.accuracy == null || row.accuracy in Accuracies.ALL) {
            "row ${row.entryId} has accuracy '${row.accuracy}', which the ledger never records"
        }
        if (row.outcome == Outcomes.REFUSED || row.accuracy !in Accuracies.ENGINE) {
            if (row.accuracy == null && (row.inputTokens != 0L || row.outputTokens != 0L)) {
                val reason = if (row.outcome == Outcomes.REFUSED) "refused_legacy" else "legacy_accuracy"
                logger.atWarn().addKeyValue("entry_id", row.entryId).log(
                    "Zeroing tokens on legacy row {} because accuracy is absent: inputTokens={}, outputTokens={}",
                    row.entryId,
                    row.inputTokens,
                    row.outputTokens,
                )
                onZeroed(reason)
            }
            // The gateway records tokens only beside an engine count and never on a refused row
            // (internal/usage/ledgerread.go), so tokens beside a stated accuracy are refused rather than zeroed.
            // A row with no accuracy comes from a control API older than the field, whose tokens are not known to be an
            // engine count.
            // It is zeroed, warned about and counted above, and stays provisional through [needsEngineCount], so the run
            // records the window INCOMPLETE instead of stopping before it can.
            require(row.accuracy == null || (row.inputTokens == 0L && row.outputTokens == 0L)) {
                if (row.outcome == Outcomes.REFUSED) "refused row ${row.entryId} carries tokens" else "row ${row.entryId} carries tokens without an engine count"
            }
            val zero = BigDecimal.ZERO.setScale(Money.LINE_SCALE)
            return RatedLine(row.entryId, row.model, 0, 0, zero, zero, row.endedAt, row.outcome, row.accuracy)
        }
        val p = byModel[row.model] ?: throw UnpricedModelException(row.model, version)
        return RatedLine(
            entryId = row.entryId,
            model = row.model,
            inputTokens = row.inputTokens,
            outputTokens = row.outputTokens,
            inputUsd = Money.tokenCost(row.inputTokens, p.inputUsdPerMillion),
            outputUsd = Money.tokenCost(row.outputTokens, p.outputUsdPerMillion),
            endedAt = row.endedAt,
            outcome = row.outcome,
            accuracy = row.accuracy,
        )
    }

    companion object {
        const val ZEROED_TOKENS_KEY = "rating.zeroed.tokens"
        private val logger = LoggerFactory.getLogger(TokenRater::class.java)
    }
}

/**
 * Whether a line's zero amount is not established by the ledger, so an invoice holding it must stay provisional.
 * A refused request never reached a backend, and a failed one whose response carried nothing the meter could read
 * served nothing it could count, so both are free by what the ledger records.
 * An estimated row served content the engine never counted, and an unknown row of any other outcome was served with no
 * count at all; zero would be a plausible wrong number for either, in an invoice nothing can change once final.
 * A line with no accuracy came from a control API too old to send it, or was written before billing stored it; it is
 * never read as exact, nor as a free failure.
 * InvoiceStore.linesNeedingAnEngineCount repeats this rule in SQL, and RateUsageJobTest holds the two together.
 */
fun needsEngineCount(outcome: String, accuracy: String?): Boolean = when {
    outcome == Outcomes.REFUSED -> false
    accuracy in Accuracies.ENGINE -> false
    accuracy == Accuracies.UNKNOWN && outcome == Outcomes.FAILED -> false
    else -> true
}

/** Request and token totals, the three quantities the metering side and the rating side must agree on. */
data class UsageTotals(val requests: Long, val inputTokens: Long, val outputTokens: Long)

enum class ReconcileStatus {
    OPEN,

    /** The lines equal a ledger the control API vouches for. */
    RECONCILED,
    MISMATCH,

    /** The lines equal a ledger that lacks something, and an administrator decided to close the window as it is. */
    SETTLED,
}

/** Exact equality on all three totals; a near match is a mismatch, because a lost or doubled row is one row. */
fun reconcile(billed: UsageTotals, metered: UsageTotals): ReconcileStatus =
    if (billed == metered) ReconcileStatus.RECONCILED else ReconcileStatus.MISMATCH
