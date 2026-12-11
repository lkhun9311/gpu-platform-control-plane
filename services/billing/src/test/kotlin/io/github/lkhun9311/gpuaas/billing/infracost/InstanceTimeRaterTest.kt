package io.github.lkhun9311.gpuaas.billing.infracost

import io.github.lkhun9311.gpuaas.billing.infracost.aws.SessionEvidence
import java.math.BigDecimal
import java.nio.file.Path
import java.time.Instant
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test

/**
 * The fixture is shaped like a session's evidence directory, with prices chosen for the test, not read from AWS.
 * Its zone and type are those of the 2026-12-07 archived session (g5.xlarge, ap-northeast-2d), whose own record holds
 * neither the instance's exact interval nor a price history, which is why the session script now writes both.
 */
class InstanceTimeRaterTest {

    private val dir: Path = Path.of(javaClass.getResource("/session-fixture/instances.tsv")!!.toURI()).parent
    private val history = SpotPriceHistory(SessionEvidence.spotSteps(dir))
    private val rater = InstanceTimeRater(history)

    @Test
    fun `a price change inside the interval splits it, and each second is rated at the price then in effect`() {
        val cost = rater.rate(SessionEvidence.intervals(dir).single())

        // 05:55:43 to 06:30:00 at the 05:40:12 price, then to 07:20:15 at the 06:30:00 price; the other zone, the
        // Windows row and the 08:00 change after the end are not used.
        assertThat(cost.segments.map { it.seconds to it.usdPerHour }).containsExactly(
            2057L to BigDecimal("0.623000"),
            3015L to BigDecimal("0.641200"),
        )
        assertThat(cost.billedSeconds).isEqualTo(5072)
        // (2057 * 0.623 + 3015 * 0.6412) / 3600 = 3214.729 / 3600, half-even at 12 places.
        assertThat(cost.usd).isEqualTo(BigDecimal("0.892980277778"))
        // Rated at the start price throughout, it would be 0.877737777778: the change is visible in the total.
        assertThat(cost.usd).isNotEqualTo(BigDecimal("0.877737777778"))
    }

    @Test
    fun `an interval that starts before any recorded price is refused, not rated at a later one`() {
        val early = InstanceInterval("gpu-1", "g5.xlarge", "ap-northeast-2d", Lifecycle.SPOT,
            Instant.parse("2026-12-07T05:30:00Z"), Instant.parse("2026-12-07T06:00:00Z"))

        assertThatThrownBy { rater.rate(early) }.isInstanceOf(NoPriceInEffectException::class.java)
    }

    @Test
    fun `a run shorter than a minute is billed the 60-second minimum`() {
        val steps = listOf(PriceStep("t", "z", Instant.parse("2026-01-01T00:00:00Z"), BigDecimal("0.36")))
        val short = InstanceInterval("gpu-1", "t", "z", Lifecycle.SPOT, Instant.parse("2026-01-01T01:00:00Z"), Instant.parse("2026-01-01T01:00:30Z"))

        val cost = InstanceTimeRater(SpotPriceHistory(steps)).rate(short)

        assertThat(cost.billedSeconds).isEqualTo(60)
        assertThat(cost.usd).isEqualTo(BigDecimal("0.006000000000"))
    }

    @Test
    fun `a session's cost is the sum of its instances, and On-Demand time is not priced from the Spot history`() {
        val start = Instant.parse("2026-01-01T00:00:00Z")
        val spot = SpotPriceHistory(listOf(PriceStep("g5.xlarge", "z", start, BigDecimal("0.36"))))
        val od = OnDemandListPrice(start, mapOf("g5.xlarge" to BigDecimal("1.006")))
        val session = InstanceTimeRater(ByLifecycle(spot, od)).rateSession(
            "s",
            listOf(
                InstanceInterval("gpu-1", "g5.xlarge", "z", Lifecycle.SPOT, start.plusSeconds(60), start.plusSeconds(3660)),
                InstanceInterval("gpu-2", "g5.xlarge", "z", Lifecycle.ON_DEMAND, start.plusSeconds(60), start.plusSeconds(660)),
            ),
        )

        assertThat(session.instances.map { it.usd }).containsExactly(BigDecimal("0.360000000000"), BigDecimal("0.167666666667"))
        assertThat(session.usd).isEqualTo(BigDecimal("0.527666666667"))
        assertThatThrownBy { rater.rate(InstanceInterval("x", "g5.xlarge", "ap-northeast-2d", Lifecycle.ON_DEMAND, start, start.plusSeconds(60))) }
            .isInstanceOf(NoPriceInEffectException::class.java)
    }

    @Test
    fun `instances tsv refuses a row it cannot read rather than skipping it`() {
        assertThatThrownBy { SessionEvidence.parseInstances("label\tinstance_type\n") }.isInstanceOf(IllegalArgumentException::class.java)
        val bad = "label\tinstance_type\tavailability_zone\tlifecycle\tlaunch_time\tend_time\tend_source\n" +
            "gpu-1\tg5.xlarge\tz\treserved\t2026-01-01T00:00:00Z\t2026-01-01T01:00:00Z\tobserved-after\n"
        assertThatThrownBy { SessionEvidence.parseInstances(bad) }.hasMessageContaining("unknown lifecycle")
    }
}
