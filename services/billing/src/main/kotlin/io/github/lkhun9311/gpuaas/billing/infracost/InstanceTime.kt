package io.github.lkhun9311.gpuaas.billing.infracost

import java.math.BigDecimal
import java.math.RoundingMode
import java.time.Duration
import java.time.Instant

enum class Lifecycle { SPOT, ON_DEMAND }

/**
 * One instance's time as a paid session recorded it.
 *
 * @param label the session's own name for the instance (gpu-1, gpu-2, ...), never the EC2 instance id
 */
data class InstanceInterval(
    val label: String,
    val instanceType: String,
    val availabilityZone: String,
    val lifecycle: Lifecycle,
    val start: Instant,
    val end: Instant,
) {
    init {
        require(start.isBefore(end)) { "$label: start $start is not before end $end" }
        // Per-second billing counts whole seconds, and the inputs (EC2 LaunchTime, Spot price timestamps) are whole
        // seconds, so a fraction means the input was not what this rating assumes.
        require(start.nano == 0 && end.nano == 0) { "$label: instance times must be whole seconds" }
    }
}

/** A price that took effect at [at] and holds until the next step for the same type and zone. */
data class PriceStep(val instanceType: String, val availabilityZone: String, val at: Instant, val usdPerHour: BigDecimal) {
    init {
        require(usdPerHour.signum() >= 0) { "a price cannot be negative: $usdPerHour" }
    }
}

/** The instance-time price source, the second of the two price sources beside the token price table. */
fun interface InstancePriceSource {
    /**
     * The price steps for [interval]'s type and zone that cover it, including the step already in effect at its start.
     * A source that cannot cover the start refuses, because rating the first seconds at a later price is a guess.
     */
    fun steps(interval: InstanceInterval): List<PriceStep>
}

class NoPriceInEffectException(message: String) : RuntimeException(message)

/** One rated stretch of an instance at a single price. */
data class Segment(val from: Instant, val to: Instant, val seconds: Long, val usdPerHour: BigDecimal)

data class InstanceCost(val interval: InstanceInterval, val billedSeconds: Long, val segments: List<Segment>, val usd: BigDecimal)

data class SessionCost(val session: String, val instances: List<InstanceCost>) {
    /** The sum of the instance costs, each already at [InstanceTimeRater.COST_SCALE] places, so the sum is exact. */
    val usd: BigDecimal get() = instances.fold(BigDecimal.ZERO.setScale(InstanceTimeRater.COST_SCALE)) { a, c -> a + c.usd }
}

/**
 * Integrates an hourly price over an instance's life, per second.
 *
 * Linux instances are billed per second with a 60-second minimum, by AWS's published rule, so the billed seconds are
 * the interval's whole seconds, raised to 60 when shorter, and the raise is charged at the price in effect at the start.
 * The seconds at each price are multiplied exactly; the one division, by 3600, happens once per instance, half-even at
 * [COST_SCALE] places, so splitting an interval at a price change does not add a rounding per segment.
 * A Spot interruption refund, if AWS grants one, is not modelled: an interrupted instance is rated as if it ran.
 */
class InstanceTimeRater(private val source: InstancePriceSource) {

    fun rate(interval: InstanceInterval): InstanceCost {
        val steps = source.steps(interval)
            .filter { it.instanceType == interval.instanceType && it.availabilityZone == interval.availabilityZone }
            .sortedBy { it.at }
        val atStart = steps.lastOrNull { !it.at.isAfter(interval.start) }
            ?: throw NoPriceInEffectException(
                "${interval.label}: no ${interval.instanceType} price in ${interval.availabilityZone} at or before " +
                    "${interval.start}; the first seconds would be rated at a guessed price",
            )
        val changes = steps.filter { it.at.isAfter(interval.start) && it.at.isBefore(interval.end) }
        val segments = ArrayList<Segment>()
        var from = interval.start
        var price = atStart.usdPerHour
        for (c in changes) {
            segments += Segment(from, c.at, Duration.between(from, c.at).seconds, price)
            from = c.at
            price = c.usdPerHour
        }
        segments += Segment(from, interval.end, Duration.between(from, interval.end).seconds, price)

        val actual = segments.sumOf { it.seconds }
        val billed = maxOf(actual, MINIMUM_SECONDS)
        var usdSeconds = segments.fold(BigDecimal.ZERO) { a, s -> a + s.usdPerHour.multiply(BigDecimal.valueOf(s.seconds)) }
        if (billed > actual) {
            usdSeconds += atStart.usdPerHour.multiply(BigDecimal.valueOf(billed - actual))
        }
        val usd = usdSeconds.divide(SECONDS_PER_HOUR, COST_SCALE, RoundingMode.HALF_EVEN)
        return InstanceCost(interval, billed, segments, usd)
    }

    fun rateSession(session: String, intervals: List<InstanceInterval>): SessionCost {
        require(intervals.isNotEmpty()) { "session $session recorded no instance" }
        require(intervals.map { it.label }.toSet().size == intervals.size) { "session $session names an instance twice" }
        return SessionCost(session, intervals.map(::rate))
    }

    companion object {
        const val COST_SCALE = 12
        const val MINIMUM_SECONDS = 60L
        private val SECONDS_PER_HOUR = BigDecimal.valueOf(3600)
    }
}

/** Spot steps from a recorded price history; an On-Demand interval is refused, since Spot prices do not apply to it. */
class SpotPriceHistory(private val steps: List<PriceStep>) : InstancePriceSource {
    override fun steps(interval: InstanceInterval): List<PriceStep> {
        if (interval.lifecycle != Lifecycle.SPOT) {
            throw NoPriceInEffectException("${interval.label} is ${interval.lifecycle}; a Spot price history does not price it")
        }
        return steps
    }
}

/** A fixed hourly list price per instance type, for On-Demand intervals. */
class OnDemandListPrice(private val epoch: Instant, private val usdPerHourByType: Map<String, BigDecimal>) : InstancePriceSource {
    override fun steps(interval: InstanceInterval): List<PriceStep> {
        if (interval.lifecycle != Lifecycle.ON_DEMAND) {
            throw NoPriceInEffectException("${interval.label} is ${interval.lifecycle}; a list price does not price it")
        }
        val p = usdPerHourByType[interval.instanceType]
            ?: throw NoPriceInEffectException("no On-Demand list price for ${interval.instanceType}")
        return listOf(PriceStep(interval.instanceType, interval.availabilityZone, epoch, p))
    }
}

/** Sends each interval to the source for its purchase option. */
class ByLifecycle(private val spot: InstancePriceSource, private val onDemand: InstancePriceSource) : InstancePriceSource {
    override fun steps(interval: InstanceInterval): List<PriceStep> = when (interval.lifecycle) {
        Lifecycle.SPOT -> spot.steps(interval)
        Lifecycle.ON_DEMAND -> onDemand.steps(interval)
    }
}
