package io.github.lkhun9311.gpuaas.billing.rating

import java.math.BigDecimal
import java.time.Instant

/** One metered row as the control API's ledger holds it: what happened, with no price attached. */
data class MeteredRow(
    val entryId: String,
    val model: String,
    val inputTokens: Long,
    val outputTokens: Long,
    val endedAt: Instant,
)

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
) {
    val amountUsd: BigDecimal get() = inputUsd + outputUsd
}

/** A row whose model the price table does not list. */
class UnpricedModelException(model: String, version: Long) :
    RuntimeException("price table version $version has no price for model $model")

/**
 * Applies one price table version to metered rows.
 * A model the table does not list is refused rather than rated at zero, because a zero line is a plausible wrong number.
 */
class TokenRater(private val version: Long, prices: Collection<TokenPrice>) {
    private val byModel = prices.associateBy { it.model }

    init {
        require(byModel.size == prices.size) { "price table version $version lists a model twice" }
    }

    fun rate(row: MeteredRow): RatedLine {
        val p = byModel[row.model] ?: throw UnpricedModelException(row.model, version)
        return RatedLine(
            entryId = row.entryId,
            model = row.model,
            inputTokens = row.inputTokens,
            outputTokens = row.outputTokens,
            inputUsd = Money.tokenCost(row.inputTokens, p.inputUsdPerMillion),
            outputUsd = Money.tokenCost(row.outputTokens, p.outputUsdPerMillion),
            endedAt = row.endedAt,
        )
    }
}

/** Request and token totals, the three quantities the metering side and the rating side must agree on. */
data class UsageTotals(val requests: Long, val inputTokens: Long, val outputTokens: Long)

enum class ReconcileStatus { OPEN, RECONCILED, MISMATCH }

/** Exact equality on all three totals; a near match is a mismatch, because a lost or doubled row is one row. */
fun reconcile(billed: UsageTotals, metered: UsageTotals): ReconcileStatus =
    if (billed == metered) ReconcileStatus.RECONCILED else ReconcileStatus.MISMATCH
