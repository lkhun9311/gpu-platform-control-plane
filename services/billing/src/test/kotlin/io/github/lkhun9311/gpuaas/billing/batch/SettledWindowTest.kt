package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.SettledGap
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageSettlement
import java.math.BigDecimal
import java.math.RoundingMode
import java.time.LocalDate
import java.time.LocalDateTime
import java.time.ZoneOffset
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.Job
import org.springframework.batch.core.JobExecution
import org.springframework.batch.core.launch.JobLauncher
import org.springframework.batch.core.repository.JobInstanceAlreadyCompleteException
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.get

/** A window the ledger cannot prove, closed by an administrator's decision that the invoice then names. */
@AutoConfigureMockMvc
class SettledWindowTest : PostgresTest() {

    @Autowired lateinit var launcher: JobLauncher

    @Autowired lateinit var rateLauncher: RateLauncher

    @Autowired lateinit var rateUsageJob: Job

    @Autowired lateinit var store: InvoiceStore

    @Autowired lateinit var mvc: MockMvc

    @BeforeEach
    fun seed() {
        seedPrices()
        fake.reset()
    }

    @AfterEach
    fun clearFaults() {
        fake.reset()
    }

    private fun scenario(tenant: String, d: Int, extra: List<UsageRecord> = emptyList()): Pair<InvoiceKey, List<UsageRecord>> {
        val (from, to) = day(d)
        val rs = rows(from, 20) + extra
        fake.set(tenant, rs)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1149, "1400")
        return InvoiceKey(tenant, from, to) to rs
    }

    private fun run(key: InvoiceKey): JobExecution = launcher.run(rateUsageJob, RateParams(key, 1).toJobParameters())

    private fun decision(id: Long, adjustment: String): UsageSettlement.Builder = UsageSettlement.newBuilder().setId(id)
        .setAdjustment(adjustment).setUnit("USD").setReason("the volume was lost in the move").setSettledAt(FakeControlApi.ts(day(1).first))

    private fun gapDecision(id: Long, adjustment: String): UsageSettlement =
        decision(id, adjustment).setGap(SettledGap.newBuilder().setSource("gw").setKey("before:L")).build()

    /** The control API's answer for a window whose gap was settled. */
    private fun settle(key: InvoiceKey, vararg decisions: UsageSettlement) {
        fake.ingestedThrough = key.from
        fake.settledThrough = key.to
        fake.settlements = decisions.toList()
    }

    private fun failure(e: JobExecution) = e.stepExecutions.flatMap { it.failureExceptions }.single()

    private fun reconciliations(key: InvoiceKey) =
        jdbc.sql("SELECT outcome, reason FROM invoice_reconciliations WHERE tenant_id = ? ORDER BY id").param(key.tenant)
            .query { r, _ -> r.getString(1) to r.getString(2) }.list()

    /** Mutation that turns this red: finalize a settled window as RECONCILED. */
    @Test
    fun `a window a gap holds stays open until it is settled and then names the decision`() {
        val (key, rs) = scenario("settled", 2)
        fake.ingestedThrough = key.from
        val before = run(key)
        assertThat(failure(before)).isInstanceOf(LedgerIncompleteException::class.java)
        assertThat(store.find(key)!!.status.name).isEqualTo("OPEN")
        assertThat(store.find(key)!!.final).isFalse()

        settle(key, gapDecision(71, "0.123456789012"))
        assertThat(run(key).status).isEqualTo(BatchStatus.COMPLETED)

        val inv = store.find(key)!!
        assertThat(inv.status.name).isEqualTo("SETTLED")
        assertThat(inv.final).isTrue()
        val exact = expectedUsd(rs) + BigDecimal("0.123456789012")
        assertThat(inv.amountUsdExact).isEqualByComparingTo(exact)
        assertThat(inv.totalUsd).isEqualTo(exact.setScale(2, RoundingMode.HALF_EVEN))
        // The adjustment is beside the rated lines and not in them.
        assertThat(store.exactAmount(key)).isEqualByComparingTo(expectedUsd(rs))
        assertThat(inv.totals!!.requests).isEqualTo(20)
        assertThat(reconciliations(key).map { it.first }).containsExactly("INCOMPLETE", "SETTLED")
        assertThat(reconciliations(key).last().second).contains("71")

        val window = "${key.from}/${key.to}"
        mvc.get("/invoices/settled?window=$window") { with(httpBasic("root", "root-pw")) }.andExpect {
            status { isOk() }
            jsonPath("$.status") { value("SETTLED") }
            jsonPath("$.settlements.length()") { value(1) }
            jsonPath("$.settlements[0].id") { value(71) }
            jsonPath("$.settlements[0].reason") { value("the volume was lost in the move") }
            jsonPath("$.settlements[0].adjustmentUsd") { value("0.123456789012") }
            jsonPath("$.settlements[0].gap.source") { value("gw") }
            jsonPath("$.settlements[0].gap.key") { value("before:L") }
            jsonPath("$.settlements[0].uncountedRequests") { value(null) }
        }
        // Mutation that turns this red: answer everyone in InvoiceController as the platform.
        for (user in listOf("dora", "vera")) {
            mvc.get("/invoices/settled?window=$window") { with(httpBasic(user, "$user-pw")) }.andExpect {
                status { isOk() }
                jsonPath("$.settlements.length()") { value(1) }
                jsonPath("$.settlements[0].length()") { value(3) }
                jsonPath("$.settlements[0].adjustmentUsd") { value("0.123456789012") }
                jsonPath("$.settlements[0].uncountedRequests") { value(null) }
                jsonPath("$.settlements[0].settledAt") { isString() }
            }
        }
    }

    /** Mutation that turns this red: apply every settlement the control API sends, needed or not. */
    @Test
    fun `a window the ledger proves is reconciled even when a decision for it exists`() {
        val (key, rs) = scenario("proven", 3)
        fake.settlements = listOf(gapDecision(72, "5"), decision(73, "5").setUncountedRequests(1).build())

        assertThat(run(key).status).isEqualTo(BatchStatus.COMPLETED)

        val inv = store.find(key)!!
        assertThat(inv.status.name).isEqualTo("RECONCILED")
        assertThat(inv.amountUsdExact).isEqualByComparingTo(expectedUsd(rs))
        assertThat(store.settlements(key)).isEmpty()
    }

    @Test
    fun `a decision that does not reach the window's end or that billing cannot apply leaves the invoice open`() {
        val (key, _) = scenario("short", 4)
        // A second gap, not settled, still holds the last hour.
        settle(key, gapDecision(74, "1"))
        fake.settledThrough = key.to.minusSeconds(3600)
        assertThat(failure(run(key))).isInstanceOf(LedgerIncompleteException::class.java)
        // A time with no decision behind it is a claim nobody made.
        settle(key)
        assertThat(failure(run(key))).isInstanceOf(LedgerIncompleteException::class.java)
        // An amount in a unit billing does not know is never read as dollars.
        settle(key, gapDecision(75, "1").toBuilder().setUnit("tokens").build())
        assertThat(run(key).status).isEqualTo(BatchStatus.FAILED)
        // An amount to take off is a refund, which billing does not make.
        settle(key, gapDecision(76, "-0.01"))
        assertThat(run(key).status).isEqualTo(BatchStatus.FAILED)

        val inv = store.find(key)!!
        assertThat(inv.status.name).isEqualTo("OPEN")
        assertThat(inv.final).isFalse()
        assertThat(store.settlements(key)).isEmpty()
    }

    @Test
    fun `a settled window whose lines differ from the ledger is still a mismatch`() {
        val (key, _) = scenario("settled-mismatch", 5)
        settle(key, gapDecision(78, "0"))
        fake.inputTokensSkew = 1

        assertThat(failure(run(key))).isInstanceOf(InvoiceMismatchException::class.java)
        assertThat(store.find(key)!!.status.name).isEqualTo("MISMATCH")
    }

    /** Mutation that turns this red: accept a decision on uncounted requests whatever number it covers. */
    @Test
    fun `uncounted requests are settled only by a decision that covers exactly their number`() {
        val (from, _) = day(6)
        val uncounted = listOf("estimated", "unknown").mapIndexed { i, a ->
            rows(from, 1)[0].toBuilder().setEntryId("u-$i").setAccuracy(a).setInputTokens(0).setOutputTokens(0)
                .setEndedAt(FakeControlApi.ts(from.plusSeconds(5L + i))).build()
        }
        val (key, rs) = scenario("uncounted-settled", 6, uncounted)
        fake.settlements = listOf(decision(79, "9").setUncountedRequests(1).build())
        assertThat(failure(run(key))).isInstanceOf(UncountedUsageException::class.java)
        // A decision on the gap says nothing about the lines.
        settle(key, gapDecision(80, "0"))
        assertThat(failure(run(key))).isInstanceOf(UncountedUsageException::class.java)

        settle(key, gapDecision(80, "0.5"), decision(79, "9").setUncountedRequests(1).build(), decision(81, "0.25").setUncountedRequests(2).build())
        assertThat(run(key).status).isEqualTo(BatchStatus.COMPLETED)

        val inv = store.find(key)!!
        assertThat(inv.status.name).isEqualTo("SETTLED")
        assertThat(inv.amountUsdExact).isEqualByComparingTo(expectedUsd(rs.take(20)) + BigDecimal("0.75"))
        assertThat(store.settlements(key).map { it.id }).containsExactly(80, 81)
    }

    /**
     * A runner that dies after it read the decision and before the finalizing commit leaves no settlement on the invoice,
     * so the next run applies it once.
     * The trigger stops the first run at the last statement of the finalizing transaction, after the decision was written.
     */
    @Test
    fun `a run killed between the decision and the finalize ends with one invoice on the next run`() {
        val (key, rs) = scenario("settled-killed", 7)
        settle(key, gapDecision(82, "0.5"))
        jdbc.sql(
            """
            CREATE FUNCTION die() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'killed'; END; $$;
            CREATE TRIGGER die_at_finalize BEFORE UPDATE ON invoices FOR EACH ROW
                WHEN (NEW.final AND NEW.tenant_id = 'settled-killed') EXECUTE FUNCTION die()""",
        ).update()
        val killed = try {
            rateLauncher.launch(RateParams(key, 1))
        } finally {
            jdbc.sql("DROP TRIGGER die_at_finalize ON invoices; DROP FUNCTION die()").update()
        }
        assertThat(failure(killed)).hasMessageContaining("killed")
        assertThat(store.find(key)!!.status.name).isEqualTo("OPEN")
        assertThat(store.settlements(key)).isEmpty()
        // A dead runner records no end, so its execution stays STARTED until it is too old to be alive.
        leaveStarted(killed)

        val next = rateLauncher.launch(RateParams(key, 1))

        assertThat(next.status).isEqualTo(BatchStatus.COMPLETED)
        val inv = store.find(key)!!
        assertThat(inv.status.name).isEqualTo("SETTLED")
        assertThat(inv.amountUsdExact).isEqualByComparingTo(expectedUsd(rs) + BigDecimal("0.5"))
        assertThat(store.settlements(key).map { it.id }).containsExactly(82)
        assertThat(jdbc.sql("SELECT count(*) FROM invoices WHERE tenant_id = 'settled-killed'").query(Long::class.java).single()).isEqualTo(1)

        // Killed after the finalize instead: the restart leaves the invoice as it is, whatever was decided since.
        leaveStarted(next)
        settle(key, gapDecision(82, "0.5"), gapDecision(83, "7"))
        assertThat(rateLauncher.launch(RateParams(key, 1)).status).isEqualTo(BatchStatus.COMPLETED)
        assertThat(store.find(key)).isEqualTo(inv)
        assertThat(store.settlements(key).map { it.id }).containsExactly(82)
    }

    private fun leaveStarted(e: JobExecution) {
        jdbc.sql("UPDATE batch_job_execution SET status = 'STARTED', exit_code = 'UNKNOWN', end_time = NULL, create_time = ? WHERE job_execution_id = ?")
            .params(LocalDateTime.now().minusHours(2), e.id).update()
        jdbc.sql("UPDATE batch_step_execution SET status = 'STARTED', exit_code = 'EXECUTING', end_time = NULL WHERE job_execution_id = ? AND step_name = 'reconcileInvoice'")
            .param(e.id).update()
    }

    /** Mutation that turns this red: drop the trigger that ties SETTLED to a stored settlement. */
    @Test
    fun `a final invoice takes no later decision and none is settled without one`() {
        val (key, _) = scenario("final-settled", 9)
        assertThat(run(key).status).isEqualTo(BatchStatus.COMPLETED)
        val before = store.find(key)!!
        settle(key, gapDecision(84, "3"))
        assertThatThrownBy { run(key) }.isInstanceOf(JobInstanceAlreadyCompleteException::class.java)
        assertThatThrownBy {
            jdbc.sql(
                """
                INSERT INTO invoice_settlements (tenant_id, window_from, window_to, settlement_id, source, gap_key, adjustment_usd, reason, settled_at)
                VALUES (?, ?, ?, 84, 'gw', 'before:L', 3, 'late', now())""",
            ).params(key.tenant, key.from.atOffset(ZoneOffset.UTC), key.to.atOffset(ZoneOffset.UTC)).update()
        }.hasMessageContaining("is final")
        assertThat(store.find(key)).isEqualTo(before)

        val (from, to) = day(10)
        val open = InvoiceKey("final-settled", from, to)
        store.open(open, 1)
        assertThatThrownBy {
            jdbc.sql(
                """
                UPDATE invoices SET status = 'SETTLED', final = true, requests = 0, input_tokens = 0, output_tokens = 0, amount_usd_exact = 0,
                    total_usd = 0.00, fx_rate_id = (SELECT min(id) FROM fx_rates), total_krw = 0, finalized_at = now()
                WHERE tenant_id = 'final-settled' AND NOT final""",
            ).update()
        }.hasMessageContaining("no settlement")
        assertThatThrownBy { jdbc.sql("UPDATE invoices SET status = 'SETTLED' WHERE tenant_id = 'final-settled' AND NOT final").update() }
            .hasMessageContaining("invoices_settled_is_final")
    }
}
