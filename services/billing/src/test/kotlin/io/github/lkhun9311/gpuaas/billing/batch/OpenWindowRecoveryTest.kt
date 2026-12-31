package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.Accuracies
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.MeteredRow
import io.github.lkhun9311.gpuaas.billing.rating.ReconcileStatus
import io.github.lkhun9311.gpuaas.billing.rating.TokenPrice
import io.github.lkhun9311.gpuaas.billing.rating.TokenRater
import io.github.lkhun9311.gpuaas.billing.run.RateCommand
import java.math.BigDecimal
import java.time.Clock
import java.time.Duration
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicReference
import kotlin.concurrent.thread
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.Job
import org.springframework.batch.core.launch.JobLauncher
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.DefaultApplicationArguments
import org.springframework.jdbc.core.JdbcTemplate
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.jdbc.datasource.SingleConnectionDataSource
import org.springframework.transaction.PlatformTransactionManager
import org.springframework.transaction.support.TransactionTemplate

/**
 * A window whose rating failed is not lost: the invoice the failure left behind can still be rated, and the schedule
 * comes back to it.
 *
 * Mutation that turns the first test red: drop the call to `store.repin` in `openInvoice`.
 * Mutation that turns the second red: drop `NOT EXISTS` from `InvoiceStore.repin`.
 * Mutation that turns the third red: launch only `planned` in `RateCommand.run`.
 * Mutation that turns the fourth red: retry every open window at the configured version in `RateCommand.owed`.
 * Mutation that turns the fifth red: drop the `FOR UPDATE` statement from `InvoiceStore.repin`.
 * Mutation that turns the sixth red: drop the `from` check in `RateCommand.owed`.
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

    @Autowired
    lateinit var txm: PlatformTransactionManager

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

    /** A price version that lists the two seeded models and `new-model`. */
    private fun versionWithNewModel(version: Long) {
        jdbc.sql("INSERT INTO token_price_versions (version, description) VALUES (?, 'with new-model')").param(version).update()
        for ((model, p) in PRICE_MICROS) {
            jdbc.sql("INSERT INTO token_prices VALUES (?, ?, ?, ?)")
                .params(version, model, BigDecimal.valueOf(p.first, 6), BigDecimal.valueOf(p.second, 6)).update()
        }
        jdbc.sql("INSERT INTO token_prices VALUES (?, 'new-model', 0.1, 0.2)").param(version).update()
    }

    private fun command(now: Instant, tenant: String, priceVersion: Long = 1) = RateCommand(
        rateLauncher,
        BillingProperties(
            controlApi = BillingProperties.ControlApi("dns:///x:1", "u", "p"),
            run = BillingProperties.Run(
                enabled = true,
                tenants = listOf(tenant),
                priceVersion = priceVersion,
                // Billing starts with the day the first of a test's runs rates, so no earlier day is owed.
                startDay = LocalDate.ofInstant(now, ZoneOffset.UTC).minusDays(1),
            ),
        ),
        Clock.fixed(now, ZoneOffset.UTC),
        store,
    )

    @Test
    fun `a window that failed on an unpriced model before any line is rated at a version that lists the model`() {
        val (from, to) = day(21)
        fake.set("repin", rows(from, 4).map { it.toBuilder().setModel("new-model").build() })
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 901, "1400")
        val key = InvoiceKey("repin", from, to)
        assertThat(run(key, 1).status).isEqualTo(BatchStatus.FAILED)
        assertThat(store.find(key)!!.priceVersion).isEqualTo(1)
        versionWithNewModel(901)

        val e = run(key, 901)

        assertThat(e.status).isEqualTo(BatchStatus.COMPLETED)
        val inv = store.find(key)!!
        assertThat(inv.priceVersion).isEqualTo(901)
        assertThat(inv.final).isTrue()
        assertThat(inv.totals!!.requests).isEqualTo(4)
    }

    @Test
    fun `an invoice that already holds lines keeps its price version`() {
        val (from, to) = day(22)
        // The first chunk of 100 commits its lines; the unpriced row is in the second.
        val rs = rows(from, 150).mapIndexed { i, r -> if (i == 140) r.toBuilder().setModel("new-model").build() else r }
        fake.set("pinned", rs)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 902, "1400")
        val key = InvoiceKey("pinned", from, to)
        assertThat(run(key, 1).status).isEqualTo(BatchStatus.FAILED)
        assertThat(store.entryIds(key)).hasSize(100)
        versionWithNewModel(902)

        val e = run(key, 902)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(e.allFailureExceptions.map { it.message }.toString()).contains("is rated with price version 1, not 902")
        assertThat(store.find(key)!!.priceVersion).isEqualTo(1)
    }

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
    fun `a scheduled run finishes a window that holds lines at the version of those lines`() {
        val (from, to) = day(28)
        val (nextFrom, nextTo) = day(29)
        fake.set("lined", rows(from, 5) + rows(nextFrom, 3))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 905, "1400")
        val failedDay = InvoiceKey("lined", from, to)
        fake.ingestedThrough = to.minusSeconds(3600)
        assertThat(run(failedDay, 1).status).isEqualTo(BatchStatus.FAILED)
        assertThat(store.entryIds(failedDay)).isNotEmpty()
        fake.reset()
        // The schedule moved to a new price version before the next night.
        versionWithNewModel(905)

        val next = command(nextTo.plus(Duration.ofMinutes(150)), "lined", priceVersion = 905)
        next.run(DefaultApplicationArguments())

        assertThat(next.exitCode).isEqualTo(0)
        assertThat(store.find(InvoiceKey("lined", nextFrom, nextTo))!!.priceVersion).isEqualTo(905)
        val inv = store.find(failedDay)!!
        assertThat(inv.final).isTrue()
        assertThat(inv.priceVersion).isEqualTo(1)
    }

    @Test
    fun `no run moves the price version under a run that is writing lines`() {
        val (from, to) = day(25)
        val key = InvoiceKey("race", from, to)
        store.open(key, 1)
        versionWithNewModel(906)
        val rater = TokenRater(1, listOf(TokenPrice(QWEN, BigDecimal("0.15"), BigDecimal("0.6"))))
        val lines = listOf(rater.rate(MeteredRow("race-0", QWEN, 10, 20, from.plusSeconds(1), "completed", Accuracies.ENGINE_FINAL)))
        val tx = TransactionTemplate(txm)
        val wrote = CountDownLatch(1)
        val commit = CountDownLatch(1)
        val writer = thread {
            tx.executeWithoutResult {
                store.upsertLinesAt(key, 1, lines)
                wrote.countDown()
                commit.await(30, TimeUnit.SECONDS)
            }
        }
        assertThat(wrote.await(30, TimeUnit.SECONDS)).isTrue()
        val moved = AtomicReference<Boolean>()
        val other = thread { moved.set(tx.execute { store.repin(key, 1, 906) }) }
        // The other run must really be waiting on the row before the writer commits, or the order proves nothing.
        var waiting = 0L
        for (i in 0 until 500) {
            waiting = jdbc.sql("SELECT count(*) FROM pg_locks WHERE NOT granted").query(Long::class.java).single()
            if (waiting > 0) break
            Thread.sleep(20)
        }
        assertThat(waiting).isGreaterThan(0)

        commit.countDown()
        writer.join(30_000)
        other.join(30_000)

        assertThat(moved.get()).isFalse()
        assertThat(store.find(key)!!.priceVersion).isEqualTo(1)

        // The other order: once an invoice has moved, lines rated at the old version are refused.
        val (from2, to2) = day(30)
        val key2 = InvoiceKey("race", from2, to2)
        store.open(key2, 1)
        assertThat(tx.execute { store.repin(key2, 1, 906) }).isTrue()
        assertThatThrownBy { store.upsertLinesAt(key2, 1, lines) }.hasMessageContaining("another run moved it")
        assertThat(store.entryIds(key2)).isEmpty()
    }

    // Mutation that turns this red: drop the first call to `store.lockReconciled` in `reconcileInvoice`.
    @Test
    fun `a run does not finalize a window another run changed after it was compared`() {
        val (from, to) = day(12)
        val key = InvoiceKey("overtaken", from, to)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 907, "1400")
        versionWithNewModel(907)
        val rater = TokenRater(907, listOf(TokenPrice(QWEN, BigDecimal("0.15"), BigDecimal("0.6"))))
        val late = listOf(rater.rate(MeteredRow("late-0", QWEN, 10, 20, from.plusSeconds(1), "completed", Accuracies.ENGINE_FINAL)))
        // The window is empty when this run compares it; the other run then moves the version and rates a late row.
        fake.set("overtaken", emptyList())
        fake.onTotals = {
            TransactionTemplate(txm).executeWithoutResult {
                check(store.repin(key, 1, 907))
                store.upsertLinesAt(key, 907, late)
            }
        }

        val e = run(key, 1)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(e.allFailureExceptions.map { it.message }.toString()).contains("another run moved it")
        val inv = store.find(key)!!
        assertThat(inv.final).isFalse()
        assertThat(inv.status).isEqualTo(ReconcileStatus.OPEN)
        assertThat(inv.priceVersion).isEqualTo(907)
    }

    // Mutation that turns this red: drop `store.lockReconciled` from the incomplete branch of `reconcileInvoice`.
    @Test
    fun `a run that finds the ledger incomplete does not reopen an invoice another run changed`() {
        val (from, to) = day(11)
        val key = InvoiceKey("overtaken-incomplete", from, to)
        versionWithNewModel(908)
        fake.set("overtaken-incomplete", emptyList())
        fake.ingestedThrough = to.minusSeconds(3600)
        fake.onTotals = {
            TransactionTemplate(txm).executeWithoutResult {
                check(store.repin(key, 1, 908))
                store.setStatus(key, ReconcileStatus.RECONCILED)
            }
        }

        val e = run(key, 1)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(e.allFailureExceptions.map { it.message }.toString()).contains("another run moved it")
        assertThat(store.find(key)!!.status).isEqualTo(ReconcileStatus.RECONCILED)
    }

    @Test
    fun `an invoice whose lines changed after the comparison is not locked for finalizing`() {
        val (from, to) = day(19)
        val key = InvoiceKey("grown", from, to)
        store.open(key, 1)
        val compared = store.billedTotals(key)
        val rater = TokenRater(1, listOf(TokenPrice(QWEN, BigDecimal("0.15"), BigDecimal("0.6"))))
        store.upsertLinesAt(key, 1, listOf(rater.rate(MeteredRow("grown-0", QWEN, 10, 20, from.plusSeconds(1), "completed", Accuracies.ENGINE_FINAL))))

        assertThatThrownBy { TransactionTemplate(txm).executeWithoutResult { store.lockReconciled(key, 1, compared) } }
            .hasMessageContaining("another run wrote lines")
    }

    // Mutation that turns this red: read the earlier windows before the day is launched.
    @Test
    fun `a backlog that cannot be read does not keep the day from being rated`() {
        val (from, to) = day(8)
        fake.set("backlog", rows(from, 3))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 909, "1400")
        val broken = JdbcTemplate(SingleConnectionDataSource("jdbc:postgresql://localhost:1/none", true))
        val cmd = RateCommand(
            rateLauncher,
            BillingProperties(
                controlApi = BillingProperties.ControlApi("dns:///x:1", "u", "p"),
                run = BillingProperties.Run(enabled = true, tenants = listOf("backlog"), priceVersion = 1, startDay = LocalDate.ofInstant(from, ZoneOffset.UTC)),
            ),
            Clock.fixed(to.plus(Duration.ofMinutes(150)), ZoneOffset.UTC),
            InvoiceStore(JdbcClient.create(broken), broken),
        )

        cmd.run(DefaultApplicationArguments())

        assertThat(cmd.exitCode).isEqualTo(1)
        assertThat(store.find(InvoiceKey("backlog", from, to))!!.final).isTrue()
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
