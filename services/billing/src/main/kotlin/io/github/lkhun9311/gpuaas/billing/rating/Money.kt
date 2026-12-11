package io.github.lkhun9311.gpuaas.billing.rating

import java.math.BigDecimal
import java.math.RoundingMode

/**
 * The one rounding rule of this service, and the scales it relies on.
 *
 * A token price has at most [PRICE_SCALE] decimal places, in USD per million tokens.
 * A line's amount is then exact: a whole token count times such a price has at most six places, and dividing by a
 * million is a shift of the decimal point, so it has at most [LINE_SCALE] places and is never rounded.
 * An invoice total is the exact sum of its lines, rounded once, half-even, to the cent ([USD_SCALE]).
 * Half-even rather than half-up, so that rounding many invoices does not push their sum upward.
 * Nothing in this service multiplies money as a double: a double cannot hold 0.1, and sums of such amounts drift.
 */
object Money {
    const val PRICE_SCALE = 6
    const val LINE_SCALE = 12
    const val USD_SCALE = 2
    val ROUNDING: RoundingMode = RoundingMode.HALF_EVEN

    private const val TOKENS_PER_PRICE_UNIT_EXPONENT = 6

    /** The exact cost of [tokens] at [usdPerMillion], at [LINE_SCALE] places. */
    fun tokenCost(tokens: Long, usdPerMillion: BigDecimal): BigDecimal {
        require(tokens >= 0) { "a token count cannot be negative: $tokens" }
        requirePrice(usdPerMillion)
        // setScale without a rounding mode throws if it would have to round, so an exactness slip cannot pass silently.
        return BigDecimal.valueOf(tokens)
            .multiply(usdPerMillion)
            .movePointLeft(TOKENS_PER_PRICE_UNIT_EXPONENT)
            .setScale(LINE_SCALE)
    }

    /** The amount an invoice states as due: the exact total, rounded once by the rule above. */
    fun payable(exactTotal: BigDecimal): BigDecimal = exactTotal.setScale(USD_SCALE, ROUNDING)

    fun requirePrice(usdPerMillion: BigDecimal) {
        require(usdPerMillion.signum() >= 0) { "a price cannot be negative: $usdPerMillion" }
        require(usdPerMillion.stripTrailingZeros().scale() <= PRICE_SCALE) {
            "a price has at most $PRICE_SCALE decimal places, so line amounts stay exact: $usdPerMillion"
        }
    }
}
