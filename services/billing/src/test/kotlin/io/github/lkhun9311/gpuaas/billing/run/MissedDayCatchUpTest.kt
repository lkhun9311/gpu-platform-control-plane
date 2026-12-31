package io.github.lkhun9311.gpuaas.billing.run

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.batch.RateLauncher
import io.github.lkhun9311.gpuaas.billing.batch.RateParams
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import java.time.Clock
import java.time.Duration
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset
import java.util.concurrent.CyclicBarrier
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.batch.core.BatchStatus
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.DefaultApplicationArguments

/**
 * A day the schedule never ran is rated by a later night, once, and no day before the tenant's start is rated.
 *
 * Mutation that turns the first test red: launch no `missed` day in `RateCommand.run`.
 * Mutation that turns the second red: prefer billing.run.start-day over the stored day in `RateCommand.billingStarts`.
 * Mutation that turns the third red: drop the `invoices_not_before_billing_start` trigger from V6.
 * Mutation that turns the fourth red: fall back to yesterday when a tenant has no start day.
 * Mutation that turns the fifth red: treat a day that an invoice overlaps in part as covered in `owedDays`.
 * The sixth has no mutation of its own: what it relies on is the invoice's primary key and the JobRepository.
 * Mutation that turns the seventh red: disable the `created_at` arm of `InvoiceStore.notFinal`.
 * Mutation that turns the eighth red: let `refuse_later_billing_start` accept any update.
 * Mutation that turns the ninth red: drop the `invoices_key_is_fixed` trigger from V6.
 * Mutation that turns the tenth red: insert the configured day without `LEAST` in `InvoiceStore.ensureBillingStart`.
 * Mutation that turns the eleventh red: drop the configured start day from the filter of `planned` in `RateCommand.run`.
 */
class MissedDayCatchUpTest : PostgresTest() {

    @Autowired
    lateinit var rateLauncher: RateLauncher

    @Autowired
    lateinit var store: InvoiceStore

    @BeforeEach
    fun seed() {
        seedPrices()
        fake.reset()
    }

    /** The UTC day 2026-10-[d], a month no other test class uses. */
    private fun oct(d: Int): Pair<Instant, Instant> {
        val from = LocalDate.of(2026, 10, d).atStartOfDay().toInstant(ZoneOffset.UTC)
        return from to from.plusSeconds(86_400)
    }

    private fun date(d: Int) = LocalDate.of(2026, 10, d)

    /** The scheduled run of the night after day [d], at 02:30 UTC. */
    private fun nightAfter(d: Int, tenant: String, startDay: LocalDate? = null) = RateCommand(
        rateLauncher,
        BillingProperties(
            controlApi = BillingProperties.ControlApi("dns:///x:1", "u", "p"),
            run = BillingProperties.Run(enabled = true, tenants = listOf(tenant), priceVersion = 1, startDay = startDay),
        ),
        Clock.fixed(oct(d).second.plus(Duration.ofMinutes(150)), ZoneOffset.UTC),
        store,
    )

    private fun seedRates(version: Int, vararg days: Int) {
        for (d in days) {
            seedRate(date(d), version, "1400")
        }
    }

    /** Every stored row of the tenant's invoices and lines as text, so any change at all shows. */
    private fun snapshot(tenant: String): List<String> = listOf("invoices", "invoice_lines", "invoice_reconciliations").flatMap { t ->
        jdbc.sql("SELECT '$t' || ':' || x::text FROM $t x WHERE tenant_id = ? ORDER BY 1").param(tenant).query(String::class.java).list()
    }

    private fun invoicedWindows(tenant: String): List<Instant> =
        jdbc.sql("SELECT window_from FROM invoices WHERE tenant_id = ? ORDER BY window_from").param(tenant)
            .query { rs, _ -> rs.getObject(1, java.time.OffsetDateTime::class.java).toInstant() }.list()

    @Test
    fun `the night after a missed night rates the missed day once, and a second run changes nothing`() {
        val t = "missed"
        fake.set(t, rows(oct(1).first, 4) + rows(oct(2).first, 6) + rows(oct(3).first, 3))
        seedRates(1101, 1, 2, 3)
        val first = nightAfter(1, t, startDay = date(1))
        first.run(DefaultApplicationArguments())
        assertThat(first.exitCode).isEqualTo(0)
        // The night after day 2 never ran.

        val next = nightAfter(3, t, startDay = date(1))
        next.run(DefaultApplicationArguments())

        assertThat(next.exitCode).isEqualTo(0)
        assertThat(invoicedWindows(t)).containsExactly(oct(1).first, oct(2).first, oct(3).first)
        val missed = store.find(InvoiceKey(t, oct(2).first, oct(2).second))!!
        assertThat(missed.final).isTrue()
        assertThat(missed.totals!!.requests).isEqualTo(6)
        assertThat(store.exactAmount(missed.key)).isEqualByComparingTo(expectedUsd(rows(oct(2).first, 6)))

        val before = snapshot(t)
        val again = nightAfter(3, t, startDay = date(1))
        again.run(DefaultApplicationArguments())

        assertThat(again.exitCode).isEqualTo(0)
        assertThat(snapshot(t)).isEqualTo(before)
    }

    @Test
    fun `no day before the stored start day is rated, whatever the configured day says later`() {
        val t = "started"
        fake.set(t, rows(oct(5).first, 2) + rows(oct(6).first, 2) + rows(oct(7).first, 2) + rows(oct(8).first, 2))
        seedRates(1102, 5, 6, 7, 8)
        store.ensureBillingStart(t, date(7))

        // A later setting names an earlier day; the stored row is what counts.
        val run = nightAfter(8, t, startDay = date(5))
        run.run(DefaultApplicationArguments())

        assertThat(run.exitCode).isEqualTo(0)
        assertThat(invoicedWindows(t)).containsExactly(oct(7).first, oct(8).first)
        assertThat(store.billingStart(t)).isEqualTo(date(7))
    }

    /** Mutation that turns this red: compare the run's own day with the configured start alone in `RateCommand.run`. */
    @Test
    fun `the nights before a stored start day rate nothing and do not fail`() {
        val t = "starts-later"
        fake.set(t, rows(oct(13).first, 2) + rows(oct(14).first, 2))
        seedRates(1112, 13, 14)
        store.ensureBillingStart(t, date(14))

        val before = nightAfter(13, t, startDay = date(1))
        before.run(DefaultApplicationArguments())
        assertThat(before.exitCode).isEqualTo(0)
        assertThat(invoicedWindows(t)).isEmpty()

        val first = nightAfter(14, t, startDay = date(1))
        first.run(DefaultApplicationArguments())
        assertThat(first.exitCode).isEqualTo(0)
        assertThat(invoicedWindows(t)).containsExactly(oct(14).first)
    }

    @Test
    fun `a window that begins before the start day is refused by the database, by hand too`() {
        val t = "refused-early"
        fake.set(t, rows(oct(10).first, 2))
        seedRates(1103, 10)
        store.ensureBillingStart(t, date(11))
        val early = InvoiceKey(t, oct(10).first, oct(10).second)

        val e = rateLauncher.launch(RateParams(early, 1))

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(e.allFailureExceptions.joinToString { it.toString() }).contains("begins before the billing start day")
        assertThat(store.find(early)).isNull()
        // A window that ends inside the first billed day still begins before it.
        assertThatThrownBy { store.open(InvoiceKey(t, oct(10).first.plusSeconds(3600), oct(11).first.plusSeconds(60)), 1) }
            .hasMessageContaining("begins before the billing start day")
    }

    @Test
    fun `a tenant with no start day is refused by name and nothing of it is rated`() {
        val t = "no-start"
        fake.set(t, rows(oct(12).first, 2))
        seedRates(1104, 12)

        val run = nightAfter(12, t, startDay = null)
        run.run(DefaultApplicationArguments())

        assertThat(run.exitCode).isEqualTo(1)
        assertThat(run.refused).containsExactly(t)
        assertThat(invoicedWindows(t)).isEmpty()
        assertThat(store.billingStart(t)).isNull()
    }

    @Test
    fun `a day an invoice covers only in part is not rated and fails the run by name`() {
        val t = "partial"
        fake.set(t, rows(oct(14).first, 2) + rows(oct(15).first, 2))
        seedRates(1105, 14, 15)
        store.ensureBillingStart(t, date(14))
        // Someone rated six hours of day 14 by hand.
        val part = InvoiceKey(t, oct(14).first.plusSeconds(6 * 3600), oct(14).first.plusSeconds(12 * 3600))
        store.open(part, 1)

        val run = nightAfter(15, t)
        run.run(DefaultApplicationArguments())

        assertThat(run.exitCode).isEqualTo(1)
        assertThat(run.partlyCovered).containsExactly(t to date(14))
        assertThat(store.find(InvoiceKey(t, oct(14).first, oct(14).second))).isNull()
        assertThat(store.find(InvoiceKey(t, oct(15).first, oct(15).second))!!.final).isTrue()
    }

    @Test
    fun `the run's own day is skipped when other invoices hold all of it and named when they hold a part`() {
        val whole = "own-day-whole"
        val part = "own-day-part"
        seedRates(1112, 16)
        val (from, to) = oct(16)
        val noon = from.plusSeconds(12 * 3600)
        for (t in listOf(whole, part)) {
            fake.set(t, rows(from, 2))
            store.ensureBillingStart(t, date(16))
            store.open(InvoiceKey(t, from, noon), 1)
        }
        store.open(InvoiceKey(whole, noon, to), 1)

        val covered = nightAfter(16, whole)
        covered.run(DefaultApplicationArguments())
        assertThat(covered.exitCode).isEqualTo(0)
        assertThat(store.find(InvoiceKey(whole, from, to))).isNull()

        val short = nightAfter(16, part)
        short.run(DefaultApplicationArguments())
        assertThat(short.exitCode).isEqualTo(1)
        assertThat(short.partlyCovered).containsExactly(part to date(16))
        assertThat(store.find(InvoiceKey(part, from, to))).isNull()
    }

    @Test
    fun `two runs catching up the same days at once leave one invoice a day`() {
        val t = "twins"
        fake.set(t, (17..20).flatMap { rows(oct(it).first, 3) })
        seedRates(1106, 17, 18, 19, 20)
        store.ensureBillingStart(t, date(17))
        val gate = CyclicBarrier(2)
        val runs = (1..2).map { nightAfter(20, t) }

        val threads = runs.map { r ->
            thread {
                gate.await(30, TimeUnit.SECONDS)
                r.run(DefaultApplicationArguments())
            }
        }
        threads.forEach { it.join(120_000) }
        // A run that lost a race reports a failure and the Kubernetes Job retries it; the retry must find nothing to do.
        val after = nightAfter(20, t)
        after.run(DefaultApplicationArguments())

        assertThat(after.exitCode).isEqualTo(0)
        assertThat(invoicedWindows(t)).containsExactly(oct(17).first, oct(18).first, oct(19).first, oct(20).first)
        for (d in 17..20) {
            val key = InvoiceKey(t, oct(d).first, oct(d).second)
            assertThat(store.find(key)!!.final).isTrue()
            assertThat(store.entryIds(key)).hasSize(3)
        }
    }

    @Test
    fun `a catch-up of an old day that failed is retried by the next night`() {
        val t = "old-failed"
        fake.set(t, rows(oct(1).first, 2) + rows(oct(22).first, 2) + rows(oct(23).first, 2))
        seedRates(1107, 1, 22, 23)
        store.ensureBillingStart(t, date(1))
        // Day 1 is far outside the retry horizon of the night after day 23, and its rating failed.
        val old = InvoiceKey(t, oct(1).first, oct(1).second)
        fake.ingestedThrough = oct(1).second.minusSeconds(60)
        assertThat(rateLauncher.launch(RateParams(old, 1)).status).isEqualTo(BatchStatus.FAILED)
        fake.reset()
        // Days 2 to 21 are closed by one hand-made window, so only the failed day is owed.
        store.open(InvoiceKey(t, oct(2).first, oct(22).first), 1)

        val run = nightAfter(23, t)
        run.run(DefaultApplicationArguments())

        assertThat(store.find(old)!!.final).isTrue()
        assertThat(store.find(InvoiceKey(t, oct(23).first, oct(23).second))!!.final).isTrue()
    }

    @Test
    fun `a start day moves only earlier and is never deleted`() {
        val t = "start-guard"
        store.ensureBillingStart(t, date(25))

        assertThatThrownBy { jdbc.sql("UPDATE tenant_billing_starts SET start_day = ? WHERE tenant_id = ?").params(date(26), t).update() }
            .hasMessageContaining("moves only earlier")
        assertThatThrownBy { jdbc.sql("DELETE FROM tenant_billing_starts WHERE tenant_id = ?").param(t).update() }
            .hasMessageContaining("append-only")
        jdbc.sql("UPDATE tenant_billing_starts SET start_day = ? WHERE tenant_id = ?").params(date(24), t).update()
        assertThat(store.billingStart(t)).isEqualTo(date(24))
        // An insert for a tenant that has a row changes nothing.
        assertThat(store.ensureBillingStart(t, date(20))).isEqualTo(date(24))
    }

    @Test
    fun `an invoice never changes its window`() {
        val t = "fixed-window"
        val key = InvoiceKey(t, oct(27).first, oct(27).second)
        store.open(key, 1)

        assertThatThrownBy {
            jdbc.sql("UPDATE invoices SET window_from = window_from - interval '1 day' WHERE tenant_id = ?").param(t).update()
        }.hasMessageContaining("never changes its tenant or window")
    }

    @Test
    fun `a start day is never set after an invoice the tenant already has`() {
        val t = "seeded"
        store.open(InvoiceKey(t, oct(28).first.plusSeconds(12 * 3600), oct(28).first.plusSeconds(18 * 3600)), 1)

        assertThat(store.ensureBillingStart(t, date(30))).isEqualTo(date(28))
    }

    @Test
    fun `a start day that could not be stored keeps a day before it from being rated`() {
        val early = "unstored-early"
        val due = "unstored-due"
        val unknown = "unstored-unknown"
        fake.set(unknown, rows(oct(29).first, 2))
        fake.set(early, rows(oct(29).first, 2))
        fake.set(due, rows(oct(29).first, 2))
        seedRates(1111, 29)
        // The command's own reads and writes fail, while the jobs it launches use the real database.
        val broken = org.springframework.jdbc.core.JdbcTemplate(
            org.springframework.jdbc.datasource.SingleConnectionDataSource("jdbc:postgresql://localhost:1/none", true),
        )
        fun night(tenant: String, start: LocalDate?) = RateCommand(
            rateLauncher,
            BillingProperties(
                controlApi = BillingProperties.ControlApi("dns:///x:1", "u", "p"),
                run = BillingProperties.Run(enabled = true, tenants = listOf(tenant), priceVersion = 1, startDay = start),
            ),
            Clock.fixed(oct(29).second.plus(Duration.ofMinutes(150)), ZoneOffset.UTC),
            InvoiceStore(org.springframework.jdbc.core.simple.JdbcClient.create(broken), broken),
        )

        // The tenant starts on the 30th, and the night rates the 29th.
        val tooEarly = night(early, date(30))
        tooEarly.run(DefaultApplicationArguments())
        val onTime = night(due, date(29))
        onTime.run(DefaultApplicationArguments())

        assertThat(tooEarly.exitCode).isEqualTo(1)
        assertThat(invoicedWindows(early)).isEmpty()
        // A day on or after the configured start is still rated when the start could not be stored.
        assertThat(onTime.exitCode).isEqualTo(1)
        assertThat(invoicedWindows(due)).containsExactly(oct(29).first)

        // With neither a stored nor a configured start the day is left alone.
        val unknownStart = night(unknown, null)
        unknownStart.run(DefaultApplicationArguments())
        assertThat(unknownStart.exitCode).isEqualTo(1)
        assertThat(unknownStart.refused).containsExactly(unknown)
        assertThat(invoicedWindows(unknown)).isEmpty()
    }
}
