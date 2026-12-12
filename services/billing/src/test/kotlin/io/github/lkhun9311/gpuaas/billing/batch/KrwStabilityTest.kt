package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.fx.FxRates
import io.github.lkhun9311.gpuaas.billing.fx.Krw
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import java.math.BigDecimal
import java.time.LocalDate
import java.time.ZoneOffset
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.Job
import org.springframework.batch.core.launch.JobLauncher
import org.springframework.beans.factory.annotation.Autowired

class KrwStabilityTest : PostgresTest() {

    @Autowired
    lateinit var launcher: JobLauncher

    @Autowired
    lateinit var rateUsageJob: Job

    @Autowired
    lateinit var store: InvoiceStore

    @Autowired
    lateinit var fx: FxRates

    @Test
    fun `an invoice's KRW is recomputed from its pinned rate, unchanged by a later correction of that day's rate`() {
        seedPrices()
        fake.reset()
        val (from, to) = day(20)
        fake.set("krw", rows(from, 40))
        val date = LocalDate.ofInstant(from, ZoneOffset.UTC)
        seedRate(date, 1, "1400.25")
        val key = InvoiceKey("krw", from, to)
        assertThat(launcher.run(rateUsageJob, RateParams(key, 1).toJobParameters()).status).isEqualTo(BatchStatus.COMPLETED)
        val inv = store.find(key)!!
        val pinned = fx.byId(inv.fxRateId!!)
        assertThat(pinned.version).isEqualTo(1)
        assertThat(inv.totalKrw).isEqualTo(inv.totalUsd!!.multiply(BigDecimal("1400.25")).setScale(0, java.math.RoundingMode.HALF_EVEN))

        // A correction of the same day's rate is stored as version 2.
        seedRate(date, 2, "1512.5")

        // A fresh lookup now finds the correction, so a recomputation that looked the rate up again would move.
        val latest = fx.latestOnOrBefore(Krw.rateDateFor(key.to))!!
        assertThat(latest.version).isEqualTo(2)
        assertThat(Krw.display(inv.totalUsd, latest)).isNotEqualTo(inv.totalKrw)
        // Recomputed from the pinned rate, the KRW is the stored figure, and the stored figure itself cannot change.
        val again = store.find(key)!!
        assertThat(Krw.display(again.totalUsd!!, fx.byId(again.fxRateId!!))).isEqualTo(inv.totalKrw)
        assertThat(again.totalKrw).isEqualTo(inv.totalKrw)
        assertThatThrownBy { jdbc.sql("UPDATE fx_rates SET krw_per_usd = 1 WHERE id = ?").param(pinned.id).update() }
            .hasMessageContaining("append-only")
        assertThatThrownBy { jdbc.sql("UPDATE invoices SET total_krw = 1 WHERE tenant_id = 'krw'").update() }
            .hasMessageContaining("is final")
    }
}
