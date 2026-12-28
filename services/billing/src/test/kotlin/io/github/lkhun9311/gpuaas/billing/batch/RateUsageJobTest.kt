package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.batch.FakeControlApi.Companion.instant
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.ReconcileStatus
import io.github.lkhun9311.gpuaas.billing.rating.TokenPrice
import io.github.lkhun9311.gpuaas.billing.rating.MeteredRow
import io.github.lkhun9311.gpuaas.billing.rating.Outcomes
import io.github.lkhun9311.gpuaas.billing.rating.needsEngineCount
import io.github.lkhun9311.gpuaas.billing.rating.TokenRater
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord
import io.grpc.Status
import io.grpc.StatusRuntimeException
import java.math.BigDecimal
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset
import java.time.temporal.ChronoUnit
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
import org.springframework.batch.core.explore.JobExplorer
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

    @Autowired
    lateinit var jobExplorer: JobExplorer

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
        assertThat(ctx.getString(UsageRowReader.CURSOR_AT)).isEqualTo(rs[99].endedAt.instant().toString())
        assertThat(ctx.getString(UsageRowReader.CURSOR_ENTRY)).isEqualTo("e-00099")

        fake.reset()
        val second = run(key)

        assertThat(second.status).isEqualTo(BatchStatus.COMPLETED)
        val rated = step(second, "rateUsage")
        // The restart asked the server for the rows after its cursor, so the server sent only the 150 the first attempt
        // had not committed; the write count is the reader's work, not the upsert's, so a cursor that sent too many
        // would show here too.
        assertThat(fake.streamsOpened.get()).isEqualTo(1)
        assertThat(fake.rowsSent.get()).isEqualTo(150)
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
        val lines = (0 until 3).map { rater.rate(MeteredRow("n-$it", QWEN, 987_654_321_987, 0, from.plusSeconds(it.toLong()), "completed", "engine_final")) }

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
        val lines = (0 until 10).map { rater.rate(MeteredRow("x-$it", QWEN, 10, 20, from.plusSeconds(it.toLong()), "completed", "engine_final")) }
        assertThat(store.upsertLines(open, lines)).isEqualTo(10)
        assertThat(store.upsertLines(open, lines)).isEqualTo(0)
        assertThat(store.billedTotals(open).requests).isEqualTo(10)
        assertThat(store.entryIds(key)).isEqualTo(rs.map { it.entryId }.sorted())
    }

    /**
     * A line written without an accuracy is provisional, so a rerate that now has the accuracy replaces its zero.
     * A line that already has one stays as it is, so a replay still writes nothing.
     * Mutation that turns this red: ON CONFLICT DO NOTHING for every line.
     */
    @Test
    fun `a rerate replaces a line stored without an accuracy and leaves a stated one`() {
        val (from, to) = day(15)
        val open = InvoiceKey("provisional", from, to)
        store.open(open, 1)
        val rater = TokenRater(1, listOf(TokenPrice(QWEN, BigDecimal("0.15"), BigDecimal("0.6"))))
        val legacy = rater.rate(MeteredRow("p-0", QWEN, 0, 0, from.plusSeconds(1), "completed", null))
        val stated = rater.rate(MeteredRow("p-1", QWEN, 10, 20, from.plusSeconds(2), "completed", "engine_final"))
        assertThat(store.upsertLines(open, listOf(legacy, stated))).isEqualTo(2)

        val known = rater.rate(MeteredRow("p-0", QWEN, 10, 20, from.plusSeconds(1), "completed", "engine_final"))
        val restated = rater.rate(MeteredRow("p-1", QWEN, 99, 99, from.plusSeconds(2), "completed", "engine_final"))
        assertThat(store.upsertLines(open, listOf(known, restated))).isEqualTo(1)

        assertThat(store.billedTotals(open).requests).isEqualTo(2)
        assertThat(store.billedTotals(open).inputTokens).isEqualTo(20)
        assertThat(store.billedTotals(open).outputTokens).isEqualTo(40)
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

    /**
     * Matching totals are not enough when both sides read the same incomplete ledger: until the control API vouches
     * for the whole window, the invoice stays OPEN with the reason recorded, and the job ends FAILED, which a later
     * launch with the same parameters restarts.
     */
    @Test
    fun `an invoice is not finalized until the control API's ledger is complete through the window's end`() {
        val (key, rs) = scenario("incomplete", 7)

        fake.ingestedThrough = key.to.minusSeconds(3600)
        val behind = run(key)
        fake.ingestedThrough = null
        val unknown = run(key)

        for (e in listOf(behind, unknown)) {
            assertThat(e.status).isEqualTo(BatchStatus.FAILED)
            assertThat(step(e, "reconcileInvoice").failureExceptions.single()).isInstanceOf(LedgerIncompleteException::class.java)
        }
        val open = store.find(key)!!
        assertThat(open.status).isEqualTo(ReconcileStatus.OPEN)
        assertThat(open.final).isFalse()
        assertThat(open.totalUsd).isNull()
        val recorded = jdbc.sql("SELECT outcome, reason FROM invoice_reconciliations WHERE tenant_id = 'incomplete' ORDER BY id")
            .query { r, _ -> r.getString(1) to r.getString(2) }.list()
        assertThat(recorded.map { it.first }).containsExactly("INCOMPLETE", "INCOMPLETE")
        assertThat(recorded[0].second).contains("complete only through")
        assertThat(recorded[1].second).contains("no ingested-through time")

        // Caught up exactly to the window's end is enough, because the window is [from, to).
        fake.ingestedThrough = key.to
        assertThat(run(key).status).isEqualTo(BatchStatus.COMPLETED)
        val done = store.find(key)!!
        assertThat(done.final).isTrue()
        assertThat(store.entryIds(key)).isEqualTo(rs.map { it.entryId }.sorted())
    }

    /**
     * The late-arrival case end to end: a record still queued in the gateway when the control API read it lands later
     * with an end time inside the window, and the control API's mark, the gateway's watermark, stays below it meanwhile.
     * The first run must leave the invoice open, and the run after the record lands must bill it.
     *
     * Mutation that turns this red: finalize without comparing ingested_through with the window's end.
     */
    @Test
    fun `a record that lands after the first read is billed, never left out of a final invoice`() {
        val (from, to) = day(19)
        val early = rows(from, 20)
        val late = early[0].toBuilder().setEntryId("late-0").setEndedAt(FakeControlApi.ts(from.plusSeconds(30))).build()
        fake.set("late", early)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400")
        val key = InvoiceKey("late", from, to)
        fake.ingestedThrough = from.plusSeconds(30)

        val first = run(key)

        assertThat(first.status).isEqualTo(BatchStatus.FAILED)
        assertThat(store.find(key)!!.final).isFalse()

        fake.set("late", early + late)
        fake.ingestedThrough = to.plusSeconds(60)
        val second = run(key)

        assertThat(second.status).isEqualTo(BatchStatus.COMPLETED)
        val inv = store.find(key)!!
        assertThat(inv.final).isTrue()
        assertThat(inv.totals!!.requests).isEqualTo(21)
        assertThat(store.entryIds(key)).contains("late-0")
        assertThat(inv.amountUsdExact).isEqualByComparingTo(expectedUsd(early + late))
    }

    /**
     * A row the engine never counted, an estimated stream or a served request the meter could not read, would rate at
     * zero and sit in an immutable invoice as if it were free.
     * So the invoice stays OPEN with the reason recorded, and the job ends FAILED, as for an incomplete ledger.
     * A control API too old to send accuracy sends the empty string, which is read as unknown, never as exact.
     *
     * Mutation that turns this red: rate every non-refused row as exact, as TokenRater did before accuracy was carried.
     */
    @Test
    fun `an invoice holding rows the engine did not count stays provisional`() {
        val (from, to) = day(11)
        val counted = rows(from, 20)
        val uncounted = listOf("estimated", "unknown", "").mapIndexed { i, a ->
            counted[0].toBuilder().setEntryId("uncounted-$i").setAccuracy(a).setInputTokens(0).setOutputTokens(0)
                .setEndedAt(FakeControlApi.ts(from.plusSeconds(5L + i))).build()
        }
        fake.set("uncounted", counted + uncounted)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400")
        val key = InvoiceKey("uncounted", from, to)

        val e = run(key)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        val inv = store.find(key)!!
        assertThat(inv.final).isFalse()
        assertThat(inv.status).isEqualTo(ReconcileStatus.OPEN)
        assertThat(inv.totalUsd).isNull()
        val reason = jdbc.sql("SELECT reason FROM invoice_reconciliations WHERE tenant_id = 'uncounted' ORDER BY id DESC LIMIT 1")
            .query(String::class.java).single()
        assertThat(reason).contains("3 lines")
    }

    /**
     * The job's own rater must record zeroed legacy tokens in the persisted step context so the count survives the process.
     *
     * Mutation that turns this red: build the job's rater without the callback.
     */
    @Test
    fun `the job counts a legacy row whose tokens it zeroes`() {
        val (from, to) = day(22)
        val counted = rows(from, 5)
        val legacy = counted[0].toBuilder().setEntryId("legacy-0").setAccuracy("").setOutcome("refused")
            .setInputTokens(7).setOutputTokens(3).setEndedAt(FakeControlApi.ts(from.plusSeconds(9))).build()
        fake.set("legacy", counted + legacy)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400")

        val execution = run(InvoiceKey("legacy", from, to))
        val rateUsage = step(execution, "rateUsage")
        val persisted = jobExplorer.getStepExecution(execution.id, rateUsage.id)!!

        assertThat(persisted.executionContext.getLong("${TokenRater.ZEROED_TOKENS_KEY}.refused_legacy"))
            .isEqualTo(1L)
    }

    /**
     * A stream cut short is priced on the engine's last running count, a lower bound, and a failed request whose
     * response carried nothing the meter could read is a zero line.
     * Both may be finalized, because each is what the ledger establishes, but neither silently: every line keeps its
     * accuracy, so the final invoice says how much of it is a lower bound and how many requests it did not price.
     *
     * Mutation that turns this red: drop accuracy from the line insert, so the final invoice cannot say which lines are
     * a lower bound.
     */
    @Test
    fun `a final invoice keeps each line's accuracy, so a lower bound is never read as exact`() {
        val (from, to) = day(12)
        val exact = rows(from, 20)
        val partial = exact[1].toBuilder().setEntryId("partial-0").setAccuracy("engine_partial").setOutcome("cut_short")
            .setEndedAt(FakeControlApi.ts(from.plusSeconds(5))).build()
        val failed = exact[0].toBuilder().setEntryId("failed-0").setAccuracy("unknown").setOutcome("failed").setStatus(502)
            .setInputTokens(0).setOutputTokens(0).setEndedAt(FakeControlApi.ts(from.plusSeconds(6))).build()
        fake.set("qualified", exact + partial + failed)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400")
        val key = InvoiceKey("qualified", from, to)

        val e = run(key)

        assertThat(e.status).isEqualTo(BatchStatus.COMPLETED)
        val inv = store.find(key)!!
        assertThat(inv.final).isTrue()
        assertThat(inv.amountUsdExact).isEqualByComparingTo(expectedUsd(exact + partial))
        val byAccuracy = jdbc.sql(
            "SELECT accuracy, count(*) FROM invoice_lines WHERE tenant_id = 'qualified' GROUP BY accuracy ORDER BY accuracy",
        ).query { r, _ -> r.getString(1) to r.getLong(2) }.list()
        assertThat(byAccuracy).containsExactly("engine_final" to 20L, "engine_partial" to 1L, "unknown" to 1L)
    }

    /**
     * The count of lines with no engine count follows [needsEngineCount] for every outcome and accuracy, a missing
     * accuracy included, and is taken in the database rather than by reading every line back.
     * A NULL accuracy is the case a plain SQL predicate gets wrong: `NOT (accuracy = 'unknown' AND ...)` is NULL for it,
     * and the row would silently drop out of the count.
     *
     * Mutation that turns this red: compare accuracy with `=` in the free-failure exclusion, so a failed line with no
     * accuracy is not counted.
     */
    @Test
    fun `lines with no engine count are counted for every outcome and accuracy, a missing one included`() {
        val (from, to) = day(21)
        val accuracies = listOf("engine_final", "engine_partial", "estimated", "unknown", null)
        val mismatches = mutableListOf<String>()
        var actualTotal = 0L
        var i = 0
        for (outcome in Outcomes.ALL) {
            for (accuracy in accuracies) {
                val key = InvoiceKey("counting-${i++}", from, to)
                store.open(key, 1)
                jdbc.sql(
                    """
                    INSERT INTO invoice_lines (tenant_id, window_from, window_to, entry_id, model, outcome, input_tokens,
                        output_tokens, input_usd, output_usd, ended_at, accuracy)
                    VALUES (?, ?, ?, ?, 'm', ?, 0, 0, 0, 0, ?, ?)""",
                ).params(
                    key.tenant, from.atOffset(ZoneOffset.UTC), to.atOffset(ZoneOffset.UTC), "c-$i", outcome,
                    from.plusSeconds(i.toLong()).atOffset(ZoneOffset.UTC), accuracy,
                ).update()
                val expectedForLine = if (needsEngineCount(outcome, accuracy)) 1L else 0L
                val actualForLine = store.linesNeedingAnEngineCount(key)
                actualTotal += actualForLine
                if (actualForLine != expectedForLine) {
                    mismatches += "outcome=$outcome, accuracy=$accuracy: expected $expectedForLine but was $actualForLine"
                }
            }
        }

        val expected = Outcomes.ALL.sumOf { o -> accuracies.count { needsEngineCount(o, it) } }.toLong()

        // Refused never counts; engine counts never count; unknown on a failed request does not; the rest do.
        assertThat(expected).isEqualTo(11)
        assertThat(mismatches).isEmpty()
        assertThat(actualTotal).isEqualTo(11)
    }

    /**
     * A line cannot leave its invoice: not out of a final one into an open one, which a check of the new parent alone
     * would allow, and not between two open ones either.
     */
    @Test
    fun `a line cannot be moved out of a final invoice or between invoices`() {
        val (final, rs) = scenario("moving", 8)
        assertThat(run(final).status).isEqualTo(BatchStatus.COMPLETED)
        val (from, to) = day(9)
        val open = InvoiceKey("moving", from, to)
        store.open(open, 1)
        val (from2, to2) = day(10)
        val open2 = InvoiceKey("moving", from2, to2)
        store.open(open2, 1)
        val rater = TokenRater(1, listOf(TokenPrice(QWEN, BigDecimal("0.15"), BigDecimal("0.6"))))
        store.upsertLines(open, listOf(rater.rate(MeteredRow("m-0", QWEN, 10, 20, from.plusSeconds(1), "completed", "engine_final"))))

        fun move(entry: String, src: InvoiceKey, dst: InvoiceKey, endedAt: Instant) = jdbc.sql(
            "UPDATE invoice_lines SET window_from = ?, window_to = ?, ended_at = ? WHERE tenant_id = 'moving' AND window_from = ? AND entry_id = ?",
        ).params(dst.from.atOffset(ZoneOffset.UTC), dst.to.atOffset(ZoneOffset.UTC), dst.from.plusSeconds(1).atOffset(ZoneOffset.UTC),
            src.from.atOffset(ZoneOffset.UTC), entry).update()

        assertThatThrownBy { move(rs[0].entryId, final, open, from) }.hasMessageContaining("cannot move")
        assertThatThrownBy { move("m-0", open, open2, from2) }.hasMessageContaining("cannot move")
        assertThat(store.entryIds(final)).hasSize(250)
        assertThat(store.entryIds(open)).containsExactly("m-0")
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
        val now = Instant.now().truncatedTo(ChronoUnit.MICROS)
        val key = InvoiceKey("future", now.minusSeconds(3600), now.plusSeconds(3600))

        assertThatThrownBy { run(key) }.isInstanceOf(JobParametersInvalidException::class.java)
        assertThat(store.find(key)).isNull()
    }
}
