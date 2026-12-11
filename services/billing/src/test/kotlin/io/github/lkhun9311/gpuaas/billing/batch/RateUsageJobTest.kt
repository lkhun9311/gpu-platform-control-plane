package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.ReconcileStatus
import io.github.lkhun9311.gpuaas.billing.rating.TokenPrice
import io.github.lkhun9311.gpuaas.billing.rating.MeteredRow
import io.github.lkhun9311.gpuaas.billing.rating.TokenRater
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord
import io.grpc.Status
import io.grpc.StatusRuntimeException
import java.math.BigDecimal
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.Timeout
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.Job
import org.springframework.batch.core.JobExecution
import org.springframework.batch.core.JobParametersInvalidException
import org.springframework.batch.core.launch.JobLauncher
import org.springframework.batch.core.repository.JobInstanceAlreadyCompleteException
import org.springframework.beans.factory.annotation.Autowired

class RateUsageJobTest : PostgresTest() {

    @Autowired
    lateinit var launcher: JobLauncher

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

    /** One tenant's 250 rows on its own day, with that day's rate stored. */
    private fun scenario(tenant: String, d: Int, n: Int = 250): Pair<InvoiceKey, List<UsageRecord>> {
        val (from, to) = day(d)
        val rs = rows(from, n)
        fake.set(tenant, rs)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400.25")
        return InvoiceKey(tenant, from, to) to rs
    }

    private fun run(key: InvoiceKey, version: Long = 1): JobExecution =
        launcher.run(rateUsageJob, RateParams(key, version).toJobParameters())

    private fun step(e: JobExecution, name: String) = e.stepExecutions.single { it.stepName == name }

    @Test
    fun `rates a window into exact lines and reconciles them with the ledger totals`() {
        val (key, rs) = scenario("happy", 1)

        val e = run(key)

        assertThat(e.status).isEqualTo(BatchStatus.COMPLETED)
        val inv = store.find(key)!!
        assertThat(inv.status).isEqualTo(ReconcileStatus.RECONCILED)
        assertThat(inv.final).isTrue()
        assertThat(inv.totals!!.requests).isEqualTo(250)
        assertThat(inv.totals.inputTokens).isEqualTo(rs.sumOf { it.inputTokens })
        assertThat(inv.totals.outputTokens).isEqualTo(rs.sumOf { it.outputTokens })
        assertThat(inv.amountUsdExact).isEqualByComparingTo(expectedUsd(rs))
        assertThat(inv.totalUsd).isEqualTo(expectedUsd(rs).setScale(2, java.math.RoundingMode.HALF_EVEN))
        assertThat(store.entryIds(key)).isEqualTo(rs.map { it.entryId }.sorted())
        // The fake refuses a call without billing's credentials, so a completed run also shows they were sent.
        assertThat(fake.streamsOpened.get()).isEqualTo(1)
    }

    @Test
    fun `refused requests with no or an unknown model reconcile as free lines instead of failing the invoice`() {
        val (from, to) = day(15)
        val billable = rows(from, 20)
        // As the gateway records a refusal (internal/gateway/usage.go, usageTrace.finish): no tokens, no cost, and the
        // model the body named, which may be nothing or a model no backend serves.
        val refused = listOf("", "no-such-model").mapIndexed { i, m ->
            billable[0].toBuilder().setEntryId("refused-$i").setModel(m).setOutcome("refused").setStatus(401)
                .setInputTokens(0).setOutputTokens(0).setEndedAt(FakeControlApi.ts(from.plusSeconds(5L + i))).build()
        }
        fake.set("refusals", billable + refused)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400")
        val key = InvoiceKey("refusals", from, to)

        val e = run(key)

        assertThat(e.status).isEqualTo(BatchStatus.COMPLETED)
        val inv = store.find(key)!!
        assertThat(inv.final).isTrue()
        // The two refusals count as requests, as the ledger counts them, and cost nothing.
        assertThat(inv.totals!!.requests).isEqualTo(22)
        assertThat(inv.amountUsdExact).isEqualByComparingTo(expectedUsd(billable))
        val outcomes = jdbc.sql("SELECT outcome FROM invoice_lines WHERE tenant_id = 'refusals' AND entry_id LIKE 'refused-%'")
            .query(String::class.java).list()
        assertThat(outcomes).containsExactly("refused", "refused")
    }

    @Test
    fun `a restart after a mid-stream failure resumes from the cursor with no duplicate and no missing line`() {
        val (key, rs) = scenario("restart", 2)
        // Rows 95..109 share one end time, so the committed cursor (after 100 rows) sits inside that group.
        fake.failAfter = 150

        val first = run(key)

        assertThat(first.status).isEqualTo(BatchStatus.FAILED)
        assertThat(step(first, "rateUsage").status).isEqualTo(BatchStatus.FAILED)
        assertThat(store.entryIds(key)).hasSize(100)
        val ctx = step(first, "rateUsage").executionContext
        assertThat(ctx.getString(UsageRowReader.CURSOR_IDS).split("\n")).containsExactly("e-00095", "e-00096", "e-00097", "e-00098", "e-00099")

        fake.reset()
        val second = run(key)

        assertThat(second.status).isEqualTo(BatchStatus.COMPLETED)
        val rated = step(second, "rateUsage")
        // The restart read the whole stream again and passed on only the 150 rows the first attempt had not committed;
        // the write count is the reader's work, not the upsert's, so a cursor that skipped too few would show here.
        assertThat(fake.rowsSent.get()).isEqualTo(250)
        assertThat(rated.readCount).isEqualTo(150)
        assertThat(rated.writeCount).isEqualTo(150)
        assertThat(store.entryIds(key)).isEqualTo(rs.map { it.entryId }.sorted())
        assertThat(store.find(key)!!.status).isEqualTo(ReconcileStatus.RECONCILED)
    }

    @Test
    fun `the invoice amount is summed in NUMERIC, so digits past a double's reach survive`() {
        val (from, to) = day(14)
        val key = InvoiceKey("numeric-sum", from, to)
        store.open(key, 1)
        val rater = TokenRater(1, listOf(TokenPrice(QWEN, BigDecimal("0.333333"), BigDecimal("0"))))
        val lines = (0 until 3).map { rater.rate(MeteredRow("n-$it", QWEN, 987_654_321_987, 0, from.plusSeconds(it.toLong()), "completed")) }

        store.upsertLines(key, lines)

        // Three times 329217.778110892671: eighteen significant digits, which a float8 sum would round at the fifteenth.
        assertThat(store.exactAmount(key)).isEqualTo(BigDecimal("987653.334332678013"))
    }

    @Test
    fun `rerunning a completed window is refused and a replayed chunk writes nothing`() {
        val (key, rs) = scenario("rerun", 3)
        assertThat(run(key).status).isEqualTo(BatchStatus.COMPLETED)
        val before = store.find(key)!!

        assertThatThrownBy { run(key) }.isInstanceOf(JobInstanceAlreadyCompleteException::class.java)

        assertThat(store.find(key)).isEqualTo(before)
        assertThat(store.entryIds(key)).hasSize(250)
        // The same lines written again, as a chunk replayed after a lost commit acknowledgement would be: on a final
        // invoice the database refuses the write, so the replay is tried on a fresh open invoice instead.
        val (from, to) = day(13)
        val open = InvoiceKey("rerun", from, to)
        store.open(open, 1)
        val rater = TokenRater(1, listOf(TokenPrice(QWEN, BigDecimal("0.15"), BigDecimal("0.6"))))
        val lines = (0 until 10).map { rater.rate(MeteredRow("x-$it", QWEN, 10, 20, from.plusSeconds(it.toLong()), "completed")) }
        assertThat(store.upsertLines(open, lines)).isEqualTo(10)
        assertThat(store.upsertLines(open, lines)).isEqualTo(0)
        assertThat(store.billedTotals(open).requests).isEqualTo(10)
        assertThat(store.entryIds(key)).isEqualTo(rs.map { it.entryId }.sorted())
    }

    @Test
    fun `a token total that differs from the ledger fails the job and leaves the invoice not final`() {
        val (key, _) = scenario("mismatch", 4)
        fake.inputTokensSkew = 1

        val e = run(key)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(step(e, "reconcileInvoice").status).isEqualTo(BatchStatus.FAILED)
        assertThat(step(e, "reconcileInvoice").failureExceptions.single()).isInstanceOf(InvoiceMismatchException::class.java)
        val inv = store.find(key)!!
        assertThat(inv.status).isEqualTo(ReconcileStatus.MISMATCH)
        assertThat(inv.final).isFalse()
        assertThat(inv.totalUsd).isNull()
        assertThat(inv.totalKrw).isNull()
        val outcomes = jdbc.sql("SELECT outcome FROM invoice_reconciliations WHERE tenant_id = 'mismatch'").query(String::class.java).list()
        assertThat(outcomes).containsExactly("MISMATCH")

        // Once the ledger agrees, the same parameters restart the job, which re-rates the window and finalizes it.
        fake.inputTokensSkew = 0
        assertThat(run(key).status).isEqualTo(BatchStatus.COMPLETED)
        assertThat(store.find(key)!!.final).isTrue()
        assertThat(store.entryIds(key)).hasSize(250)
    }

    // A client without a stream deadline would wait on the stalled server forever; the timeout turns that into a failure.
    @Test
    @Timeout(60)
    fun `a stream that outlives its deadline fails the step and the job stays restartable`() {
        val (key, rs) = scenario("deadline", 5)
        fake.stallAfter = 120

        val first = run(key)

        assertThat(first.status).isEqualTo(BatchStatus.FAILED)
        val failed = step(first, "rateUsage")
        assertThat(failed.status).isEqualTo(BatchStatus.FAILED)
        val cause = failed.failureExceptions.single()
        assertThat(cause).isInstanceOf(StatusRuntimeException::class.java)
        assertThat((cause as StatusRuntimeException).status.code).isEqualTo(Status.Code.DEADLINE_EXCEEDED)
        assertThat(store.entryIds(key)).hasSize(100)
        assertThat(store.find(key)!!.final).isFalse()

        fake.reset()
        val second = run(key)
        assertThat(second.status).isEqualTo(BatchStatus.COMPLETED)
        assertThat(store.entryIds(key)).isEqualTo(rs.map { it.entryId }.sorted())
    }

    @Test
    fun `a model the price table does not list fails the job instead of rating it at zero`() {
        val (from, to) = day(6)
        val unpriced = rows(from, 3).map { it.toBuilder().setModel("unlisted-model").build() }
        fake.set("unpriced", unpriced)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400")
        val key = InvoiceKey("unpriced", from, to)

        val e = run(key)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(store.entryIds(key)).isEmpty()
        assertThat(store.find(key)!!.final).isFalse()
    }

    @Test
    fun `a window that has not ended is refused before anything runs`() {
        val now = Instant.now()
        val key = InvoiceKey("future", now.minusSeconds(3600), now.plusSeconds(3600))

        assertThatThrownBy { run(key) }.isInstanceOf(JobParametersInvalidException::class.java)
        assertThat(store.find(key)).isNull()
    }
}
