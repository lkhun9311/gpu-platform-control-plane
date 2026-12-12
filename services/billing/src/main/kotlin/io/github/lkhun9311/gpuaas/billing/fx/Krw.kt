package io.github.lkhun9311.gpuaas.billing.fx

import java.math.BigDecimal
import java.math.RoundingMode
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset

/**
 * One stored USD/KRW daily rate.
 * A correction is a new version for the same date, never an edit, so an invoice that pinned [id] keeps its rate.
 *
 * @param source who published the rate, as recorded when it was stored
 * @param sourceDate the date the source states for the rate, which may differ from [rateDate] for a carried-over rate
 */
data class FxRate(
    val id: Long,
    val rateDate: LocalDate,
    val version: Int,
    val krwPerUsd: BigDecimal,
    val source: String,
    val sourceDate: LocalDate,
)

/** The stored rates; rating only ever reads them, and nothing here fetches one. */
interface FxRates {
    /** The latest version of the latest rate dated on or before [date], or null if none is stored. */
    fun latestOnOrBefore(date: LocalDate): FxRate?

    fun byId(id: Long): FxRate
}

object Krw {
    /** KRW has no minor unit in use, so the display amount is whole won, rounded half-even like the USD total. */
    const val SCALE = 0

    /** The display amount of a payable USD total at a stored rate; VAT is not included, because this service rates no tax. */
    fun display(payableUsd: BigDecimal, rate: FxRate): BigDecimal =
        payableUsd.multiply(rate.krwPerUsd).setScale(SCALE, RoundingMode.HALF_EVEN)

    /** The UTC day of a window's last moment, so a daily window [D, D+1) is converted at D's rate. */
    fun rateDateFor(windowTo: Instant): LocalDate = windowTo.minusNanos(1).atOffset(ZoneOffset.UTC).toLocalDate()
}
