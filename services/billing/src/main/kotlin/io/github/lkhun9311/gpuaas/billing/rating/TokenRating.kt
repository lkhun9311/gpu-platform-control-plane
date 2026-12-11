package io.github.lkhun9311.gpuaas.billing.rating

import java.math.BigDecimal
import java.time.Instant

/**
 * One metered row as the control API's ledger holds it: what happened, with no price attached.
 *
 * @param outcome the gateway's outcome (internal/usage/store.go): completed, cut_short, incomplete, failed or refused
 */
data class MeteredRow(
    val entryId: String,
    val model: String,
    val inputTokens: Long,
    val outputTokens: Long,
    val endedAt: Instant,
    val outcome: String,
)

/** The gateway's outcome names, as internal/usage/store.go defines them and the ledger stores them. */
object Outcomes {
    /** A request the gateway answered itself (bad key, quota, unknown model) without handing it to a backend. */
    const val REFUSED = "refused"
    val ALL = setOf("completed", "cut_short", "incomplete", "failed", REFUSED)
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
 */
class TokenRater(private val version: Long, prices: Collection<TokenPrice>) {
    private val byModel = prices.associateBy { it.model }

    init {
        require(byModel.size == prices.size) { "price table version $version lists a model twice" }
    }

    fun rate(row: MeteredRow): RatedLine {
        require(row.outcome in Outcomes.ALL) { "row ${row.entryId} has outcome '${row.outcome}', which the ledger never records" }
        if (row.outcome == Outcomes.REFUSED) {
            // The gateway refuses to record tokens on a refused row (internal/usage/ledgerread.go), so tokens here mean
            // the row is not what this rule assumes, and it is not silently zeroed.
            require(row.inputTokens == 0L && row.outputTokens == 0L) { "refused row ${row.entryId} carries tokens" }
            val zero = BigDecimal.ZERO.setScale(Money.LINE_SCALE)
            return RatedLine(row.entryId, row.model, 0, 0, zero, zero, row.endedAt, row.outcome)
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
        )
    }
}

/** Request and token totals, the three quantities the metering side and the rating side must agree on. */
data class UsageTotals(val requests: Long, val inputTokens: Long, val outputTokens: Long)

enum class ReconcileStatus { OPEN, RECONCILED, MISMATCH }

/** Exact equality on all three totals; a near match is a mismatch, because a lost or doubled row is one row. */
fun reconcile(billed: UsageTotals, metered: UsageTotals): ReconcileStatus =
    if (billed == metered) ReconcileStatus.RECONCILED else ReconcileStatus.MISMATCH
