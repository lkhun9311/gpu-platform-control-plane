package io.github.lkhun9311.gpuaas.billing.rating

import java.math.BigDecimal
import java.time.Instant

/** A gap in one gateway's ledger, as the control API names it. */
data class GapRef(val source: String, val key: String)

/**
 * An administrator's decision, made at the control API, to accept usage its ledger cannot establish.
 * It is about [gap] or about [uncountedRequests], never both.
 *
 * @param adjustmentUsd what the invoice adds, or takes off when negative, on a line of its own
 */
data class Settlement(
    val id: Long,
    val gap: GapRef?,
    val uncountedRequests: Long?,
    val adjustmentUsd: BigDecimal,
    val reason: String,
    val settledAt: Instant,
)
