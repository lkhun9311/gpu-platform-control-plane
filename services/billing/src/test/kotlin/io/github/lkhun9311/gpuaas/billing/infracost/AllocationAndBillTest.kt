package io.github.lkhun9311.gpuaas.billing.infracost

import io.github.lkhun9311.gpuaas.billing.infracost.aws.JsonFileActualCostSource
import java.math.BigDecimal
import java.nio.file.Files
import java.nio.file.Path
import java.time.Instant
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.io.TempDir

class AllocationAndBillTest {

    private val allocator: CostAllocator = ReservedGpuSecondsAllocator()

    @Test
    fun `cost is split by reserved GPU-seconds and the shares sum to the cost exactly`() {
        // Reserved seconds in the ratio 1:1:1 of a cost that does not divide by three at 12 places.
        val shares = allocator.allocate(
            BigDecimal("1.000000000000"),
            listOf(TenantGpuUse("b", BigDecimal("50")), TenantGpuUse("a", BigDecimal("50")), TenantGpuUse("c", BigDecimal("50"))),
        )

        assertThat(shares.values.fold(BigDecimal.ZERO, BigDecimal::add)).isEqualTo(BigDecimal("1.000000000000"))
        // The one leftover unit goes to the first name among equal remainders, so the result does not depend on order.
        assertThat(shares).containsEntry("a", BigDecimal("0.333333333334"))
            .containsEntry("b", BigDecimal("0.333333333333"))
            .containsEntry("c", BigDecimal("0.333333333333"))
    }

    @Test
    fun `the split follows reserved time, not device time or tokens`() {
        // The two arms of the queue lab's finding (results/INDEX.md, 2026-09-06): reserved 51.084 and 50.802 GPU-seconds,
        // busy 48.115 and 12.193 device-seconds; the shares follow the reservations, nearly equal, not the 4x device gap.
        val shares = allocator.allocate(
            BigDecimal("0.892980277778"),
            listOf(
                TenantGpuUse("busy", BigDecimal("51.084"), deviceBusySeconds = BigDecimal("48.115"), tokens = 900),
                TenantGpuUse("idle", BigDecimal("50.802"), deviceBusySeconds = BigDecimal("12.193"), tokens = 100),
            ),
        )

        // Exact shares 0.447725933985153... and 0.445254343792846...; the one leftover unit goes to the larger remainder.
        assertThat(shares["busy"]).isEqualTo(BigDecimal("0.447725933985"))
        assertThat(shares["idle"]).isEqualTo(BigDecimal("0.445254343793"))
        assertThatThrownBy { allocator.allocate(BigDecimal.ONE, listOf(TenantGpuUse("x", BigDecimal.ZERO))) }
            .isInstanceOf(IllegalArgumentException::class.java)
    }

    @Test
    fun `the imported bill is compared with the estimate on the compute line only`(@TempDir dir: Path) {
        Files.writeString(
            dir.resolve("s1.json"),
            """
            {"session": "s1", "source": "hand-entered from Cost Explorer",
             "lines": [{"service": "Amazon Elastic Compute Cloud - Compute", "usd": "0.95"},
                       {"service": "Amazon Elastic Container Service for Kubernetes", "usd": "0.20"},
                       {"service": "EC2 - Other", "usd": "0.07"}]}
            """.trimIndent(),
        )
        val source = JsonFileActualCostSource(dir)
        val start = Instant.parse("2026-01-01T00:00:00Z")
        val estimate = InstanceTimeRater(SpotPriceHistory(listOf(PriceStep("t", "z", start, BigDecimal("0.9")))))
            .rateSession("s1", listOf(InstanceInterval("gpu-1", "t", "z", Lifecycle.SPOT, start, start.plusSeconds(3600))))

        val cmp = EstimateReconciliation.compare(estimate, source.actual("s1")!!)

        assertThat(cmp.computeDifferenceUsd).isEqualByComparingTo("0.05")
        assertThat(cmp.otherUsd).hasSize(2)
        assertThat(cmp.actualTotalUsd).isEqualByComparingTo("1.22")
        assertThat(source.actual("not-imported")).isNull()
    }

    @Test
    fun `a bill with a numeric amount or no compute line is refused`(@TempDir dir: Path) {
        Files.writeString(dir.resolve("n.json"), """{"session": "n", "source": "x", "lines": [{"service": "a", "usd": 0.1}]}""")
        Files.writeString(dir.resolve("o.json"), """{"session": "o", "source": "x", "lines": [{"service": "EC2 - Other", "usd": "0.1"}]}""")
        val source = JsonFileActualCostSource(dir)
        assertThatThrownBy { source.actual("n") }.hasMessageContaining("decimal string")
        val estimate = SessionCost("o", emptyList())
        assertThatThrownBy { EstimateReconciliation.compare(estimate, source.actual("o")!!) }.hasMessageContaining("no 'Amazon")
    }
}
