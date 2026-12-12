package io.github.lkhun9311.gpuaas.billing.rating

import io.micrometer.core.instrument.simple.SimpleMeterRegistry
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
        val line = rater.rate(MeteredRow("e", "m", 500_000, 250_000, Instant.EPOCH, "completed", "engine_final"))
        assertThat(line.amountUsd).isEqualTo(BigDecimal("1.000000000000"))
        assertThatThrownBy { rater.rate(MeteredRow("e", "other", 1, 1, Instant.EPOCH, "completed", "engine_final")) }
            .isInstanceOf(UnpricedModelException::class.java)
    }

    @Test
    fun `a refused request is a free line that keeps its outcome, and only a refused one`() {
        val rater = TokenRater(7, listOf(TokenPrice("m", BigDecimal("1"), BigDecimal("2"))))

        // Refused before routing: the body named no model, or one nothing serves.
        for (model in listOf("", "no-such-model")) {
            val line = rater.rate(MeteredRow("r", model, 0, 0, Instant.EPOCH, "refused", "unknown"))
            assertThat(line.amountUsd).isEqualByComparingTo("0")
            assertThat(line.outcome).isEqualTo("refused")
            assertThat(line.model).isEqualTo(model)
        }
        // A failed request reached a backend, so it is billable and its model must be priced even with no tokens.
        assertThatThrownBy { rater.rate(MeteredRow("f", "no-such-model", 0, 0, Instant.EPOCH, "failed", "engine_final")) }
            .isInstanceOf(UnpricedModelException::class.java)
        // A refused row with tokens, or an outcome the ledger never records, is not what the rule assumes.
        assertThatThrownBy { rater.rate(MeteredRow("r", "m", 1, 0, Instant.EPOCH, "refused", "unknown")) }.hasMessageContaining("carries tokens")
        assertThatThrownBy { rater.rate(MeteredRow("x", "m", 1, 0, Instant.EPOCH, "ok", "engine_final")) }.hasMessageContaining("never records")
    }

    /**
     * A control API older than the accuracy field sends rows with tokens and no accuracy.
     * Those tokens are not known to be an engine count, so the row becomes a zero line that stays provisional, and the
     * run records the window INCOMPLETE rather than aborting before it can say why.
     * Mutation that turns this red: refuse tokens on a row with no accuracy, as on one that says it has no count.
     */
    @Test
    fun `a row from before the accuracy field is a provisional zero line, not a refusal`() {
        val registry = SimpleMeterRegistry()
        val rater = TokenRater(7, listOf(TokenPrice("m", BigDecimal("1"), BigDecimal("2"))), registry)
        val line = rater.rate(MeteredRow("legacy", "m", 500, 250, Instant.EPOCH, "completed", null))
        assertThat(line.amountUsd).isEqualByComparingTo("0")
        assertThat(line.accuracy).isNull()
        assertThat(needsEngineCount(line.outcome, line.accuracy)).isTrue()
        assertThat(registry.counter(TokenRater.ZEROED_TOKENS_COUNTER, "reason", "legacy_accuracy").count()).isEqualTo(1.0)
        // A row that says it has no engine count and still carries tokens is not what the rule assumes.
        assertThatThrownBy { rater.rate(MeteredRow("e", "m", 1, 0, Instant.EPOCH, "completed", "estimated")) }
            .hasMessageContaining("without an engine count")
    }

    @Test
    fun `legacy refused tokens are zeroed visibly while ordinary rows do not increment the counter`() {
        val registry = SimpleMeterRegistry()
        val rater = TokenRater(7, listOf(TokenPrice("m", BigDecimal("1"), BigDecimal("2"))), registry)
        val counter = registry.counter(TokenRater.ZEROED_TOKENS_COUNTER, "reason", "refused_legacy")

        val ordinary = rater.rate(MeteredRow("ordinary", "m", 5, 2, Instant.EPOCH, "completed", "engine_final"))
        assertThat(ordinary.amountUsd).isGreaterThan(BigDecimal.ZERO)
        assertThat(counter.count()).isZero()

        val legacy = rater.rate(MeteredRow("legacy-refused", "m", 5, 2, Instant.EPOCH, "refused", null))
        assertThat(legacy.inputTokens).isZero()
        assertThat(legacy.outputTokens).isZero()
        assertThat(legacy.amountUsd).isEqualByComparingTo("0")
        assertThat(counter.count()).isEqualTo(1.0)
    }

    @Test
    fun `reconciliation is exact equality of all three totals`() {
        assertThat(reconcile(UsageTotals(3, 10, 20), UsageTotals(3, 10, 20))).isEqualTo(ReconcileStatus.RECONCILED)
        assertThat(reconcile(UsageTotals(3, 10, 20), UsageTotals(3, 10, 21))).isEqualTo(ReconcileStatus.MISMATCH)
        assertThat(reconcile(UsageTotals(3, 10, 20), UsageTotals(4, 10, 20))).isEqualTo(ReconcileStatus.MISMATCH)
    }
}
