package io.github.lkhun9311.gpuaas.billing.rating

import java.math.BigDecimal
import java.time.Duration
import java.time.Instant

/**
 * A stretch of time over which the GPU meter listed without a longer pause than it allows.
 * Both ends are times of lists and both are inside the span.
 */
data class MeterSpan(val from: Instant, val through: Instant)

/** One pod's row of the GPU meter's ledger, as the meter exports it. */
data class MeterInterval(
    val uid: String,
    val namespace: String,
    val name: String,
    val gpus: Long,
    val state: String,
    val startedAt: Instant,
    val endedAt: Instant?,
    val lastSeenRunning: Instant?,
    val startIncomplete: Boolean,
    val policyChanged: Boolean,
)

/** A pod the meter saw and could give no time: it held GPUs at some moment from [createdAt] to [firstSeenAt]. */
data class UnplacedPod(
    val uid: String,
    val namespace: String,
    val name: String,
    val gpus: Long,
    val reason: String,
    val createdAt: Instant,
    val firstSeenAt: Instant,
)

/** The meter's answer for one tenant and window; [tenant], [from] and [to] repeat the question. */
data class GpuMeterPage(
    val resource: String,
    val tenant: String,
    val from: Instant,
    val to: Instant,
    val coverage: List<MeterSpan>,
    val intervals: List<MeterInterval>,
    val unplaced: List<UnplacedPod>,
)

/** Where the GPU meter's rows come from. */
interface GpuMeterSource {
    /**
     * False when no meter is configured.
     * GPU time is then not rated at all, and an invoice says so by carrying no GPU figure, never a zero.
     */
    val configured: Boolean

    /** The meter's rows for [key]; called only when [configured]. */
    fun read(key: InvoiceKey): GpuMeterPage
}

/** Where GPU prices come from: USD per GPU-second for each GPU class in a price version. */
interface GpuPriceSource {
    fun prices(version: Long): Map<String, BigDecimal>
}

/**
 * One pod's GPU time inside one invoice window.
 *
 * [heldFrom] and [heldTo] are the pod's interval clipped to the window, and [gpuNanos] is `gpus × (heldTo − heldFrom)`
 * in nanoseconds, so the line can be recomputed from its own fields and traced to the ledger row [podUid] names.
 * [ledgerState] is the state the row had when it was rated.
 */
data class GpuLine(
    val podUid: String,
    val namespace: String,
    val podName: String,
    val gpuClass: String,
    val gpus: Long,
    val heldFrom: Instant,
    val heldTo: Instant,
    val gpuNanos: Long,
    val evidence: String,
    val ledgerState: String,
    val startIncomplete: Boolean,
    val policyChanged: Boolean,
    val usdPerGpuSecond: BigDecimal,
    val usd: BigDecimal,
)

sealed interface GpuRating {
    /** Every row of the window could be rated, and [covered] is the span that vouches for the whole of it. */
    data class Rated(val gpuClass: String, val covered: MeterSpan, val lines: List<GpuLine>) : GpuRating {
        val gpuNanos: Long get() = lines.fold(0L) { sum, l -> Math.addExact(sum, l.gpuNanos) }
        val usdExact: BigDecimal get() = lines.fold(BigDecimal.ZERO.setScale(Money.GPU_LINE_SCALE)) { sum, l -> sum + l.usd }
    }

    /** The window cannot be rated, and each reason names what is missing. */
    data class Refused(val reasons: List<String>) : GpuRating
}

/** How the end of a line's time is known. */
object GpuEvidence {
    /** The kubelet wrote the finish. */
    const val OBSERVED = "observed"

    /** A list at or after the window's end still showed the pod not terminal, so it held its GPUs to that end. */
    const val RUNNING_AT_WINDOW_END = "running_at_window_end"

    /**
     * The pod ended at a moment nothing recorded, and it is billed to the last list that saw it running.
     * That is a lower bound of the time the pod object existed, and not proof that its containers ran so long.
     */
    const val LIST_TIME = "list_time"
}

/**
 * Turns the meter's rows for one window into GPU lines, or refuses the window.
 *
 * A window is refused rather than rated low whenever the ledger cannot show what happened in it:
 * time no coverage span holds, a pod the meter could not time, a row still open that no list saw at the window's end,
 * and a row with neither a finish nor a sighting.
 * Reading any of them as zero GPU time would bill nothing for time a tenant may have held.
 */
object GpuRater {
    private const val OPEN = "open"
    private const val OBSERVED = "observed"
    private const val UNOBSERVED_END = "unobserved_end"
    private const val END_UNKNOWN = "end_unknown"
    private const val NANOS_PER_SECOND = 1_000_000_000L

    fun rate(key: InvoiceKey, page: GpuMeterPage, usdPerGpuSecond: Map<String, BigDecimal>): GpuRating {
        // An answer to another question is an error of the transport, not a property of the window.
        check(page.tenant == key.tenant && page.from == key.from && page.to == key.to) {
            "the GPU meter answered for ${page.tenant} [${page.from}, ${page.to}) and was asked for $key"
        }
        check(page.resource.isNotBlank()) { "the GPU meter named no resource for $key" }
        val reasons = mutableListOf<String>()
        for ((from, to) in uncovered(key, page.coverage)) {
            reasons += "the GPU meter has no record of [$from, $to)"
        }
        for (u in page.unplaced) {
            reasons += "pod ${u.namespace}/${u.name} (${u.uid}) held ${u.gpus} GPUs at a time the meter could not read " +
                "(${u.reason}); it was created at ${u.createdAt} and first seen so at ${u.firstSeenAt}"
        }
        val price = usdPerGpuSecond[page.resource]
        if (price == null && page.intervals.isNotEmpty()) {
            reasons += "GPU class ${page.resource} has no price in this price version"
        }
        val lines = page.intervals.mapNotNull { lineOf(key, page.resource, it, price, reasons) }
        if (reasons.isNotEmpty()) {
            return GpuRating.Refused(reasons)
        }
        // No reason was given, so one span holds the window: spans never touch, and two could not hold it together.
        val covered = page.coverage.first { !it.from.isAfter(key.from) && !it.through.isBefore(key.to) }
        return GpuRating.Rated(page.resource, covered, lines.sortedBy { it.podUid })
    }

    /** The line of one row, or null when the row holds no time in the window or something is missing, which [reasons] then names. */
    private fun lineOf(key: InvoiceKey, gpuClass: String, iv: MeterInterval, price: BigDecimal?, reasons: MutableList<String>): GpuLine? {
        if (iv.gpus <= 0) {
            reasons += "${podOf(iv)} is recorded with ${iv.gpus} GPUs"
            return null
        }
        val end = endOf(key, iv, reasons)
        val heldFrom = maxOf(iv.startedAt, key.from)
        // A row that only touches the window holds no time in it, and a line of nothing is not written.
        return if (price == null || end == null || !minOf(end.at, key.to).isAfter(heldFrom)) {
            null
        } else {
            val heldTo = minOf(end.at, key.to)
            val gpuNanos = Math.multiplyExact(iv.gpus, Duration.between(heldFrom, heldTo).toNanos())
            GpuLine(
                podUid = iv.uid,
                namespace = iv.namespace,
                podName = iv.name,
                gpuClass = gpuClass,
                gpus = iv.gpus,
                heldFrom = heldFrom,
                heldTo = heldTo,
                gpuNanos = gpuNanos,
                evidence = end.evidence,
                ledgerState = iv.state,
                startIncomplete = iv.startIncomplete,
                policyChanged = iv.policyChanged,
                usdPerGpuSecond = price,
                usd = Money.gpuCost(gpuNanos, price),
            )
        }
    }

    /** When a row's time ends for this window, and how that is known. */
    private data class End(val at: Instant, val evidence: String)

    private fun endOf(key: InvoiceKey, iv: MeterInterval, reasons: MutableList<String>): End? {
        val seen = iv.lastSeenRunning
        val seenToTheEnd = seen != null && !seen.isBefore(key.to)
        val end = when (iv.state) {
            OBSERVED -> iv.endedAt?.let { End(it, GpuEvidence.OBSERVED) }
            OPEN -> if (seenToTheEnd) End(key.to, GpuEvidence.RUNNING_AT_WINDOW_END) else null
            UNOBSERVED_END, END_UNKNOWN ->
                if (seenToTheEnd) End(key.to, GpuEvidence.RUNNING_AT_WINDOW_END) else seen?.let { End(it, GpuEvidence.LIST_TIME) }
            else -> null
        }
        if (end == null) {
            reasons += podOf(iv) + whyNoEnd(iv)
        }
        return end
    }

    private fun whyNoEnd(iv: MeterInterval) = when (iv.state) {
        OBSERVED -> " is recorded as observed and has no end"
        OPEN -> " is still open and was last seen running at ${iv.lastSeenRunning}, before the window's end"
        UNOBSERVED_END, END_UNKNOWN -> " ended at a time nothing recorded and no list saw it running"
        else -> " has state ${iv.state}, which billing does not know how to rate"
    }

    private fun podOf(iv: MeterInterval) = "pod ${iv.namespace}/${iv.name} (${iv.uid})"

    /**
     * The parts of the window no span holds, oldest first.
     * A span holds the instants from its first list to its last, both included.
     */
    fun uncovered(key: InvoiceKey, coverage: List<MeterSpan>): List<Pair<Instant, Instant>> {
        val gaps = mutableListOf<Pair<Instant, Instant>>()
        var held = key.from
        for (s in coverage.sortedBy { it.from }) {
            if (!held.isBefore(key.to)) {
                break
            }
            if (s.from.isAfter(held)) {
                gaps += held to minOf(s.from, key.to)
            }
            held = maxOf(held, s.through)
        }
        if (held.isBefore(key.to)) {
            gaps += held to key.to
        }
        return gaps.filter { it.first.isBefore(it.second) }
    }

    /** Nanoseconds since the epoch, the form the meter's ledger keeps its times in. */
    fun unixNanos(i: Instant): Long = Math.addExact(Math.multiplyExact(i.epochSecond, NANOS_PER_SECOND), i.nano.toLong())
}
