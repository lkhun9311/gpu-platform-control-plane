package io.github.lkhun9311.gpuaas.billing.rating

import java.math.BigDecimal
import java.time.Instant
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test

class MoneyTest {

    @Test
    fun `line amounts are exact where the same sum in doubles drifts`() {
        // 100,000 tokens at $1 per million is $0.10 a line, and ten lines are $1.00.
        val price = BigDecimal("1")
        var asDouble = 0.0
        var exact = BigDecimal.ZERO
        repeat(10) {
            asDouble += 100_000 * 1.0 / 1_000_000
            exact += Money.tokenCost(100_000, price)
        }
        // The double sum is 0.9999999999999999, which is the drift this service must not have.
        assertThat(asDouble).isNotEqualTo(1.0)
        assertThat(exact).isEqualTo(BigDecimal("1.000000000000"))
        assertThat(Money.payable(exact)).isEqualTo(BigDecimal("1.00"))
    }

    @Test
    fun `a line carries every decimal place of a six-place price, unrounded`() {
        assertThat(Money.tokenCost(1, BigDecimal("0.000001"))).isEqualTo(BigDecimal("0.000000000001"))
        assertThat(Money.tokenCost(123_456_789, BigDecimal("2.718281"))).isEqualTo(BigDecimal("335.590243859709"))
        // Eighteen significant digits, more than a double holds: computed as a double it ends ...892600, not ...892671.
        assertThat(Money.tokenCost(987_654_321_987, BigDecimal("0.333333"))).isEqualTo(BigDecimal("329217.778110892671"))
        assertThatThrownBy { Money.tokenCost(1, BigDecimal("0.0000001")) }.isInstanceOf(IllegalArgumentException::class.java)
    }

    @Test
    fun `the invoice total is rounded once, half-even, to the cent`() {
        assertThat(Money.payable(BigDecimal("0.125000000000"))).isEqualTo(BigDecimal("0.12"))
        assertThat(Money.payable(BigDecimal("0.135000000000"))).isEqualTo(BigDecimal("0.14"))
        assertThat(Money.payable(BigDecimal("0.125000000001"))).isEqualTo(BigDecimal("0.13"))
    }

    @Test
    fun `a rater refuses a model its table does not list`() {
        val rater = TokenRater(7, listOf(TokenPrice("m", BigDecimal("1"), BigDecimal("2"))))
        val line = rater.rate(MeteredRow("e", "m", 500_000, 250_000, Instant.EPOCH))
        assertThat(line.amountUsd).isEqualTo(BigDecimal("1.000000000000"))
        assertThatThrownBy { rater.rate(MeteredRow("e", "other", 1, 1, Instant.EPOCH)) }
            .isInstanceOf(UnpricedModelException::class.java)
    }

    @Test
    fun `reconciliation is exact equality of all three totals`() {
        assertThat(reconcile(UsageTotals(3, 10, 20), UsageTotals(3, 10, 20))).isEqualTo(ReconcileStatus.RECONCILED)
        assertThat(reconcile(UsageTotals(3, 10, 20), UsageTotals(3, 10, 21))).isEqualTo(ReconcileStatus.MISMATCH)
        assertThat(reconcile(UsageTotals(3, 10, 20), UsageTotals(4, 10, 20))).isEqualTo(ReconcileStatus.MISMATCH)
    }
}
