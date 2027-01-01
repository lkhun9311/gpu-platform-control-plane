package io.github.lkhun9311.gpuaas.billing.rating

import java.math.BigDecimal
import java.math.RoundingMode

/**
 * The one rounding rule of this service, and the scales it relies on.
 *
 * A token price has at most [PRICE_SCALE] decimal places, in USD per million tokens.
 * A line's amount is then exact: a whole token count times such a price has at most six places, and dividing by a
 * million is a shift of the decimal point, so it has at most [LINE_SCALE] places and is never rounded.
 * A GPU line is exact in the same way ([gpuCost]).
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

    /**
     * A GPU price has at most this many decimal places, in USD per GPU-second.
     * It is per second and not per hour because an hour is 3600 s and a division by 3600 does not end in decimal, so a
     * line priced per hour would have to be rounded.
     */
    const val GPU_PRICE_SCALE = 9

    /** GPU-nanoseconds times such a price, with the point moved nine places, has at most this many places. */
    const val GPU_LINE_SCALE = 18

    private const val NANOS_PER_SECOND_EXPONENT = 9

    /** The exact cost of [gpuNanos] GPU-nanoseconds at [usdPerGpuSecond], at [GPU_LINE_SCALE] places. */
    fun gpuCost(gpuNanos: Long, usdPerGpuSecond: BigDecimal): BigDecimal {
        require(gpuNanos >= 0) { "GPU time cannot be negative: $gpuNanos" }
        require(usdPerGpuSecond.signum() >= 0) { "a price cannot be negative: $usdPerGpuSecond" }
        require(usdPerGpuSecond.stripTrailingZeros().scale() <= GPU_PRICE_SCALE) {
            "a GPU price has at most $GPU_PRICE_SCALE decimal places, so line amounts stay exact: $usdPerGpuSecond"
        }
        // As for tokens: setScale without a rounding mode throws if it would have to round.
        return BigDecimal.valueOf(gpuNanos)
            .multiply(usdPerGpuSecond)
            .movePointLeft(NANOS_PER_SECOND_EXPONENT)
            .setScale(GPU_LINE_SCALE)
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
