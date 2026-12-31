package io.github.lkhun9311.gpuaas.billing.rating

import java.math.BigDecimal
import java.math.BigInteger
import java.time.Instant
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test

/**
 * The rules that turn the GPU meter's rows into money, without a database or a transport.
 *
 * Mutation that turns the first test red: round `Money.gpuCost` to twelve places.
 * Mutation that turns the second red: bill an interval to its own end instead of the window's in `GpuRater.rate`.
 * Mutation that turns the third red: return no gap from `GpuRater.uncovered`.
 * Mutation that turns the fourth red: skip the unplaced pods in `GpuRater.rate`.
 * Mutation that turns the fifth red: bill an open row to the window's end whenever it was seen at all.
 * Mutation that turns the sixth red: read a missing price as zero.
 */
class GpuRatingTest {
    private val from = Instant.parse("2026-12-01T00:00:00Z")
    private val to = Instant.parse("2026-12-02T00:00:00Z")
    private val key = InvoiceKey("team-a", from, to)
    private val gpuClass = "nvidia.com/gpu"

    /** One dollar an hour, rounded once to nine places when the price was set. */
    private val price = BigDecimal("0.000277778")
    private val prices = mapOf(gpuClass to price)
    private val whole = listOf(MeterSpan(from.minusSeconds(3600), to.plusSeconds(3600)))

    private fun page(
        intervals: List<MeterInterval> = emptyList(),
        coverage: List<MeterSpan> = whole,
        unplaced: List<UnplacedPod> = emptyList(),
    ) = GpuMeterPage(gpuClass, "team-a", from, to, coverage, intervals, unplaced)

    private fun observed(uid: String, gpus: Long, start: Instant, end: Instant, startIncomplete: Boolean = false) =
        MeterInterval(uid, "ns-a", uid, gpus, "observed", start, end, null, startIncomplete, false)

    private fun rated(p: GpuMeterPage, k: InvoiceKey = key) = GpuRater.rate(k, p, prices) as GpuRating.Rated

    private fun refused(p: GpuMeterPage, pr: Map<String, BigDecimal> = prices) = (GpuRater.rate(key, p, pr) as GpuRating.Refused).reasons

    @Test
    fun `a line is the gpus times the nanoseconds held times the price, exactly`() {
        // Two GPUs for 600.000000001 s.
        val start = from.plusSeconds(3600)
        val r = rated(page(listOf(observed("u-1", 2, start, start.plusSeconds(600).plusNanos(1)))))

        val line = r.lines.single()
        assertThat(line.gpuNanos).isEqualTo(1_200_000_000_002L)
        // Recomputed in integers: GPU-nanoseconds times the price in units of 1e-9 USD, at scale 18.
        val expected = BigDecimal(BigInteger.valueOf(1_200_000_000_002L).multiply(BigInteger.valueOf(277_778L)), 18)
        assertThat(line.usd).isEqualTo(expected)
        assertThat(line.usd.toPlainString()).isEqualTo("0.333333600000555556")
        assertThat(line.evidence).isEqualTo(GpuEvidence.OBSERVED)
        assertThat(r.gpuNanos).isEqualTo(line.gpuNanos)
        assertThat(r.usdExact).isEqualTo(expected)
        assertThatThrownBy { Money.gpuCost(1, BigDecimal("0.0000000001")) }.hasMessageContaining("at most 9 decimal places")
    }

    @Test
    fun `an interval that crosses midnight is split between the two days and the parts add up`() {
        val start = to.minusSeconds(1800)
        val end = to.plusSeconds(5400)
        val iv = observed("u-cross", 1, start, end)
        val nextKey = InvoiceKey("team-a", to, to.plusSeconds(86_400))
        val nextPage = GpuMeterPage(gpuClass, "team-a", nextKey.from, nextKey.to, listOf(MeterSpan(from, nextKey.to.plusSeconds(1))), listOf(iv), emptyList())

        val first = rated(page(listOf(iv))).lines.single()
        val second = rated(nextPage, nextKey).lines.single()

        assertThat(first.heldFrom).isEqualTo(start)
        assertThat(first.heldTo).isEqualTo(to)
        assertThat(second.heldFrom).isEqualTo(to)
        assertThat(second.heldTo).isEqualTo(end)
        assertThat(first.gpuNanos + second.gpuNanos).isEqualTo(7200L * 1_000_000_000L)
        // An interval that only touches the window holds no time in it and gets no line.
        assertThat(rated(page(listOf(observed("u-before", 1, from.minusSeconds(60), from)))).lines).isEmpty()
    }

    @Test
    fun `a window the coverage does not hold is refused and every uncovered span is named`() {
        val coverage = listOf(
            MeterSpan(from.minusSeconds(10), from.plusSeconds(3600)),
            MeterSpan(from.plusSeconds(4200), to.minusSeconds(60)),
        )

        val reasons = refused(page(listOf(observed("u-1", 1, from.plusSeconds(10), from.plusSeconds(20))), coverage))

        assertThat(reasons).containsExactly(
            "the GPU meter has no record of [2026-12-01T01:00:00Z, 2026-12-01T01:10:00Z)",
            "the GPU meter has no record of [2026-12-01T23:59:00Z, 2026-12-02T00:00:00Z)",
        )
        assertThat(refused(page(coverage = emptyList()))).containsExactly("the GPU meter has no record of [$from, $to)")
        // A span that begins at the window's start and one that ends at its end hold it.
        assertThat(rated(page(coverage = listOf(MeterSpan(from, to)))).lines).isEmpty()
        assertThat(refused(page(coverage = listOf(MeterSpan(from.plusNanos(1000), to))))).hasSize(1)
        assertThat(refused(page(coverage = listOf(MeterSpan(from, to.minusNanos(1000)))))).hasSize(1)
    }

    @Test
    fun `a pod the meter saw and could not time refuses the window by name`() {
        val u = UnplacedPod("u-lost", "ns-a", "lost", 2, "start_lost", from.plusSeconds(50), from.plusSeconds(7300))

        val reasons = refused(page(unplaced = listOf(u)))

        assertThat(reasons.single()).contains("pod ns-a/lost (u-lost) held 2 GPUs at a time the meter could not read")
    }

    @Test
    fun `how a row ends decides its evidence, and a row nothing vouches for is refused`() {
        val start = from.plusSeconds(100)
        fun row(uid: String, state: String, seen: Instant?) = MeterInterval(uid, "ns-a", uid, 1, state, start, null, seen, false, false)

        val r = rated(
            page(
                listOf(
                    row("a-open", "open", to.plusSeconds(5)),
                    row("b-gone", "unobserved_end", from.plusSeconds(700)),
                    row("c-noend", "end_unknown", to),
                    observed("d-lower", 1, start, start.plusSeconds(60), startIncomplete = true),
                ),
            ),
        )

        assertThat(r.lines.map { it.podUid to it.evidence }).containsExactly(
            "a-open" to GpuEvidence.RUNNING_AT_WINDOW_END,
            "b-gone" to GpuEvidence.LIST_TIME,
            "c-noend" to GpuEvidence.RUNNING_AT_WINDOW_END,
            "d-lower" to GpuEvidence.OBSERVED,
        )
        assertThat(r.lines[0].heldTo).isEqualTo(to)
        assertThat(r.lines[1].heldTo).isEqualTo(from.plusSeconds(700))
        assertThat(r.lines[3].startIncomplete).isTrue()
        assertThat(r.lines.map { it.ledgerState }).containsExactly("open", "unobserved_end", "end_unknown", "observed")

        assertThat(refused(page(listOf(row("stale", "open", to.minusSeconds(1))))).single())
            .contains("pod ns-a/stale (stale) is still open and was last seen running at 2026-12-01T23:59:59Z")
        assertThat(refused(page(listOf(row("blind", "end_unknown", null)))).single()).contains("no list saw it running")
        assertThat(refused(page(listOf(row("odd", "paused", to)))).single()).contains("has state paused")
    }

    @Test
    fun `a class with no price is refused, and a window with no row needs none`() {
        val iv = observed("u-1", 1, from.plusSeconds(10), from.plusSeconds(20))

        assertThat(refused(page(listOf(iv)), emptyMap()).single()).isEqualTo("GPU class nvidia.com/gpu has no price in this price version")
        val empty = GpuRater.rate(key, page(), emptyMap()) as GpuRating.Rated
        assertThat(empty.lines).isEmpty()
        assertThat(empty.gpuNanos).isZero()
    }

    @Test
    fun `an answer to another question is an error, not a rating`() {
        val other = GpuMeterPage(gpuClass, "team-b", from, to, whole, emptyList(), emptyList())
        val shifted = GpuMeterPage(gpuClass, "team-a", from.plusSeconds(86_400), to.plusSeconds(86_400), whole, emptyList(), emptyList())

        assertThatThrownBy { GpuRater.rate(key, other, prices) }.hasMessageContaining("was asked for")
        assertThatThrownBy { GpuRater.rate(key, shifted, prices) }.hasMessageContaining("was asked for")
    }

    @Test
    fun `GPU time too large to hold is refused rather than wrapped`() {
        val iv = observed("u-huge", Long.MAX_VALUE / 1000, from, to)

        assertThatThrownBy { GpuRater.rate(key, page(listOf(iv)), prices) }.isInstanceOf(ArithmeticException::class.java)
    }
}
