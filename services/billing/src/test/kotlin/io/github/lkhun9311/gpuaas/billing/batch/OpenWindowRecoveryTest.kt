package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.ReconcileStatus
import io.github.lkhun9311.gpuaas.billing.run.RateCommand
import java.time.Clock
import java.time.Duration
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.Job
import org.springframework.batch.core.launch.JobLauncher
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.DefaultApplicationArguments

/**
 * A window whose rating failed is not lost: the invoice the failure left behind can still be rated, and the schedule
 * comes back to it.
 *
 * Mutation that turns the first test red: launch only `planned` in `RateCommand.run`.
 * Mutation that turns the second red: drop the `from` check in `RateCommand.owed`.
 */
class OpenWindowRecoveryTest : PostgresTest() {

    @Autowired
    lateinit var launcher: JobLauncher

    @Autowired
    lateinit var rateLauncher: RateLauncher

    @Autowired
    lateinit var rateUsageJob: Job

    @Autowired
    lateinit var store: InvoiceStore

    @BeforeEach
    fun seed() {
        seedPrices()
        fake.reset()
    }

    @AfterEach
    fun clearFaults() {
        fake.reset()
    }

    private fun run(key: InvoiceKey, version: Long) = launcher.run(rateUsageJob, RateParams(key, version).toJobParameters())

    private fun command(now: Instant, tenant: String) = RateCommand(
        rateLauncher,
        BillingProperties(
            controlApi = BillingProperties.ControlApi("dns:///x:1", "u", "p"),
            run = BillingProperties.Run(enabled = true, tenants = listOf(tenant), priceVersion = 1),
        ),
        Clock.fixed(now, ZoneOffset.UTC),
        store,
    )

    @Test
    fun `a scheduled run rates again the day an earlier run left open`() {
        val (from, to) = day(23)
        val (nextFrom, nextTo) = day(24)
        fake.set("owed", rows(from, 5) + rows(nextFrom, 3))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 903, "1400")
        val failedDay = InvoiceKey("owed", from, to)
        // The control API's copy had stopped an hour before the day's end when its own night ran.
        fake.ingestedThrough = to.minusSeconds(3600)
        val first = command(to.plus(Duration.ofMinutes(150)), "owed")
        first.run(DefaultApplicationArguments())
        assertThat(first.exitCode).isEqualTo(1)
        assertThat(store.find(failedDay)!!.final).isFalse()
        fake.reset()

        val next = command(nextTo.plus(Duration.ofMinutes(150)), "owed")
        next.run(DefaultApplicationArguments())

        assertThat(next.exitCode).isEqualTo(0)
        assertThat(store.find(InvoiceKey("owed", nextFrom, nextTo))!!.final).isTrue()
        val inv = store.find(failedDay)!!
        assertThat(inv.status).isEqualTo(ReconcileStatus.RECONCILED)
        assertThat(inv.final).isTrue()
        assertThat(inv.totals!!.requests).isEqualTo(5)
    }

    @Test
    fun `a run with an explicit window rates that window only`() {
        val (from, to) = day(26)
        val (laterFrom, laterTo) = day(27)
        fake.set("explicit", rows(from, 5) + rows(laterFrom, 3))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 904, "1400")
        val open = InvoiceKey("explicit", from, to)
        fake.ingestedThrough = to.minusSeconds(3600)
        assertThat(run(open, 1).status).isEqualTo(BatchStatus.FAILED)
        fake.reset()

        val cmd = command(laterTo.plus(Duration.ofDays(2)), "explicit")
        cmd.run(DefaultApplicationArguments("--from=$laterFrom", "--to=$laterTo"))

        assertThat(cmd.exitCode).isEqualTo(0)
        assertThat(store.find(InvoiceKey("explicit", laterFrom, laterTo))!!.final).isTrue()
        assertThat(store.find(open)!!.final).isFalse()
    }
}
