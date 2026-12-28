package io.github.lkhun9311.gpuaas.billing.run

import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import java.time.Clock
import java.time.Instant
import java.time.ZoneOffset
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test
import org.springframework.boot.DefaultApplicationArguments

class RateCommandPlanTest {

    private val props = BillingProperties(
        controlApi = BillingProperties.ControlApi("dns:///x:1", "u", "p"),
        run = BillingProperties.Run(enabled = true, tenants = listOf("load", "probe"), priceVersion = 3),
    )
    private val clock = Clock.fixed(Instant.parse("2026-12-12T02:30:00Z"), ZoneOffset.UTC)

    private fun plan(vararg args: String) = RateCommand.plan(DefaultApplicationArguments(*args), props, clock)

    @Test
    fun `with no arguments it rates yesterday for every configured tenant`() {
        val p = plan()

        assertThat(p.map { it.key.tenant }).containsExactly("load", "probe")
        assertThat(p.map { it.key.from }.toSet()).containsExactly(Instant.parse("2026-12-11T00:00:00Z"))
        assertThat(p.map { it.key.to }.toSet()).containsExactly(Instant.parse("2026-12-12T00:00:00Z"))
        assertThat(p.map { it.priceVersion }.toSet()).containsExactly(3L)
    }

    @Test
    fun `an explicit window and tenant rate a missed day instead of yesterday`() {
        val p = plan("--from=2026-12-01T00:00:00Z", "--to=2026-12-02T00:00:00Z", "--tenant=load")

        assertThat(p).hasSize(1)
        assertThat(p[0].key.tenant).isEqualTo("load")
        assertThat(p[0].key.from).isEqualTo(Instant.parse("2026-12-01T00:00:00Z"))
        assertThat(p[0].key.to).isEqualTo(Instant.parse("2026-12-02T00:00:00Z"))
    }

    @Test
    fun `half a window, or a bound that is not an instant, is refused rather than completed from the clock`() {
        assertThatThrownBy { plan("--from=2026-12-01T00:00:00Z") }.hasMessageContaining("go together")
        assertThatThrownBy { plan("--from=2026-12-01", "--to=2026-12-02T00:00:00Z") }.hasMessageContaining("ISO-8601")
        assertThatThrownBy { plan("--from=2026-12-02T00:00:00Z", "--to=2026-12-01T00:00:00Z") }
            .isInstanceOf(IllegalArgumentException::class.java)
        assertThatThrownBy { plan("--from=2026-12-01T00:00:00Z", "--to=2026-12-02T00:00:00.000000100Z") }
            .hasMessageContaining("finer than a microsecond")
    }
}
