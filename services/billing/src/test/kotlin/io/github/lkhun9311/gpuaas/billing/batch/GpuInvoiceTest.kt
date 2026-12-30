package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.GpuMeterPage
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.MeterInterval
import io.github.lkhun9311.gpuaas.billing.rating.MeterSpan
import io.github.lkhun9311.gpuaas.billing.rating.Money
import io.github.lkhun9311.gpuaas.billing.rating.ReconcileStatus
import io.github.lkhun9311.gpuaas.billing.rating.UnplacedPod
import java.math.BigDecimal
import java.math.BigInteger
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.Job
import org.springframework.batch.core.launch.JobLauncher
import org.springframework.batch.core.repository.JobInstanceAlreadyCompleteException
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.get

/**
 * GPU time as a part of the invoice, against a real Postgres, with the meter's answer set by each test.
 *
 * Mutation that turns the first test red: leave the GPU amount out of the exact total in `reconcileInvoice`.
 * Mutation that turns the second red: do not fail the step on a refusal in `rateGpuTime`.
 * Mutation that turns the fourth red: run `rateUsage` before `rateGpuTime` in `rateUsageJob`.
 * Mutation that turns the fifth red: drop the `invoice_gpu_lines_frozen_when_final` trigger from V7.
 * Mutation that turns the seventh red: leave the GPU rows in place in `InvoiceStore.repin`, or let it move an invoice
 * with GPU lines whatever `dropGpuLines` says.
 * Mutation that turns the one after it red: freeze `gpu_prices` once its version is used, as `token_prices` is.
 * Mutation that turns the last red: drop the check for GPU lines of an earlier attempt from `rateGpuTime`.
 * Mutation that turns the eighth red: drop the `invoices_gpu_figures_match_lines` trigger from V7.
 * Mutation that turns the ninth red: drop the coverage CHECK from `invoice_gpu_ratings` in V7.
 * Mutation that turns the tenth red: finalize without asking whether a meter is configured in `reconcileInvoice`.
 */
@AutoConfigureMockMvc
class GpuInvoiceTest : PostgresTest() {

    @Autowired
    lateinit var launcher: JobLauncher

    @Autowired
    lateinit var rateUsageJob: Job

    @Autowired
    lateinit var store: InvoiceStore

    @Autowired
    lateinit var meter: FakeGpuMeter

    @Autowired
    lateinit var mvc: MockMvc

    private val gpuClass = "nvidia.com/gpu"

    /** USD per GPU-second in units of 1e-9 USD, so a test recomputes a line in integers. */
    private val priceNanoUsd = 277_778L

    @BeforeEach
    fun seed() {
        seedPrices()
        fake.reset()
        meter.reset()
    }

    @AfterEach
    fun noMeterForOtherTests() {
        meter.reset()
    }

    /** The UTC day 2026-09-[d], a month no other test class uses. */
    private fun sep(d: Int): Pair<Instant, Instant> {
        val from = LocalDate.of(2026, 9, d).atStartOfDay().toInstant(ZoneOffset.UTC)
        return from to from.plusSeconds(86_400)
    }

    /**
     * The UTC day 2026-07-[d], in a month where no test stores an exchange rate before its own failure.
     * A rating there fails at the exchange rate after its lines are written, which leaves an open invoice with lines.
     */
    private fun noRateDay(d: Int): Pair<Instant, Instant> {
        val from = LocalDate.of(2026, 7, d).atStartOfDay().toInstant(ZoneOffset.UTC)
        return from to from.plusSeconds(86_400)
    }

    /** A price version with version 1's token prices and, unless [gpu] is false, a price for the GPU class. */
    private fun version(v: Long, gpu: Boolean = true, gpuPriceNanoUsd: Long = priceNanoUsd) {
        jdbc.sql("INSERT INTO token_price_versions (version, description) VALUES (?, 'with a gpu price')").param(v).update()
        for ((model, p) in PRICE_MICROS) {
            jdbc.sql("INSERT INTO token_prices VALUES (?, ?, ?, ?)")
                .params(v, model, BigDecimal.valueOf(p.first, 6), BigDecimal.valueOf(p.second, 6)).update()
        }
        if (gpu) {
            jdbc.sql("INSERT INTO gpu_prices VALUES (?, ?, ?)").params(v, gpuClass, BigDecimal.valueOf(gpuPriceNanoUsd, 9)).update()
        }
    }

    private fun whole(key: InvoiceKey) = listOf(MeterSpan(key.from.minusSeconds(600), key.to.plusSeconds(600)))

    private fun page(
        key: InvoiceKey,
        intervals: List<MeterInterval> = emptyList(),
        coverage: List<MeterSpan> = whole(key),
        unplaced: List<UnplacedPod> = emptyList(),
    ) = GpuMeterPage(gpuClass, key.tenant, key.from, key.to, coverage, intervals, unplaced)

    private fun held(uid: String, gpus: Long, start: Instant, seconds: Long) =
        MeterInterval(uid, "ns-a", uid, gpus, "observed", start, start.plusSeconds(seconds), null, false, false)

    private fun run(key: InvoiceKey, version: Long) = launcher.run(rateUsageJob, RateParams(key, version).toJobParameters())

    private fun lastReason(key: InvoiceKey): String = jdbc.sql(
        "SELECT reason FROM invoice_reconciliations WHERE tenant_id = ? AND outcome = 'INCOMPLETE' ORDER BY id DESC LIMIT 1",
    ).param(key.tenant).query(String::class.java).single()

    private fun gpuLines(tenant: String): List<String> =
        jdbc.sql("SELECT x::text FROM invoice_gpu_lines x WHERE tenant_id = ? ORDER BY 1").param(tenant).query(String::class.java).list()

    @Test
    fun `a pod that held one GPU for a known time gives a line of that time times the price, and the total holds it`() {
        val (from, to) = sep(1)
        val key = InvoiceKey("gpu-one", from, to)
        version(2001)
        val tokens = rows(from, 4)
        fake.set(key.tenant, tokens)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 2001, "1400")
        meter.set(key.tenant) { page(it, listOf(held("pod-uid-1", 1, from.plusSeconds(7200), 600))) }

        val e = run(key, 2001)

        assertThat(e.status).isEqualTo(BatchStatus.COMPLETED)
        // 600 s of one GPU, in integers: 600e9 GPU-nanoseconds times 277778e-9 USD, at scale 18.
        val gpuUsd = BigDecimal(BigInteger.valueOf(600_000_000_000L).multiply(BigInteger.valueOf(priceNanoUsd)), 18)
        assertThat(gpuUsd.toPlainString()).isEqualTo("0.166666800000000000")
        val line = jdbc.sql(
            """
            SELECT pod_uid, gpus, held_to_unix_nanos - held_from_unix_nanos, gpu_nanos, usd, evidence FROM invoice_gpu_lines
            WHERE tenant_id = ?""",
        ).param(key.tenant).query { rs, _ ->
            listOf(rs.getString(1), rs.getLong(2), rs.getLong(3), rs.getLong(4), rs.getBigDecimal(5), rs.getString(6))
        }.single()
        assertThat(line.subList(0, 4)).isEqualTo(listOf("pod-uid-1", 1L, 600_000_000_000L, 600_000_000_000L))
        assertThat(line[4] as BigDecimal).isEqualByComparingTo(gpuUsd)
        assertThat(line[5]).isEqualTo("observed")
        val inv = store.find(key)!!
        assertThat(inv.final).isTrue()
        assertThat(inv.status).isEqualTo(ReconcileStatus.RECONCILED)
        val exact = expectedUsd(tokens) + gpuUsd
        assertThat(inv.amountUsdExact).isEqualByComparingTo(exact)
        // Rounded once, on the sum of token and GPU lines.
        assertThat(inv.totalUsd).isEqualTo(Money.payable(exact))
        assertThat(store.gpuRating(key)!!.gpuNanos).isEqualTo(600_000_000_000L)

        mvc.get("/invoices/gpu-one?window=$from/$to") { with(httpBasic("root", "root-pw")) }.andExpect {
            status { isOk() }
            jsonPath("$.gpu.gpuClass") { value(gpuClass) }
            jsonPath("$.gpu.lines") { value(1) }
            jsonPath("$.gpu.gpuSeconds") { value("600") }
            jsonPath("$.gpu.amountUsdExact") { value("0.166666800000000000") }
            jsonPath("$.gpu.byEvidence[0].evidence") { value("observed") }
        }
    }

    @Test
    fun `a dropped meter interval keeps the invoice from being finalised and is named, until the ledger covers it`() {
        val (from, to) = sep(3)
        val key = InvoiceKey("gpu-gap", from, to)
        version(2002)
        fake.set(key.tenant, rows(from, 2))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 2002, "1400")
        val pod = held("pod-uid-2", 2, from.plusSeconds(100), 50)
        // The meter was down from 10:00 to 10:20.
        val broken = listOf(MeterSpan(from.minusSeconds(60), from.plusSeconds(36_000)), MeterSpan(from.plusSeconds(37_200), to.plusSeconds(60)))
        meter.set(key.tenant) { page(it, listOf(pod), broken) }

        val e = run(key, 2002)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(e.allFailureExceptions.joinToString { it.toString() }).contains("GpuLedgerIncompleteException")
        val inv = store.find(key)!!
        assertThat(inv.final).isFalse()
        assertThat(inv.status).isEqualTo(ReconcileStatus.OPEN)
        assertThat(lastReason(key)).isEqualTo(
            "GPU time cannot be rated: the GPU meter has no record of [2026-09-03T10:00:00Z, 2026-09-03T10:20:00Z)",
        )
        // Nothing of the refused window was written: not a GPU line, and not a token line either.
        assertThat(gpuLines(key.tenant)).isEmpty()
        assertThat(store.gpuRating(key)).isNull()
        assertThat(store.entryIds(key)).isEmpty()

        meter.set(key.tenant) { page(it, listOf(pod)) }
        val again = run(key, 2002)

        assertThat(again.status).isEqualTo(BatchStatus.COMPLETED)
        assertThat(store.find(key)!!.final).isTrue()
        assertThat(store.gpuRating(key)!!.gpuNanos).isEqualTo(100_000_000_000L)
    }

    @Test
    fun `a pod the meter could not time keeps the invoice open and is named`() {
        val (from, to) = sep(5)
        val key = InvoiceKey("gpu-unplaced", from, to)
        version(2003)
        fake.set(key.tenant, rows(from, 2))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 2003, "1400")
        val lost = UnplacedPod("pod-uid-lost", "ns-a", "trainer-0", 4, "start_lost", from.plusSeconds(10), from.plusSeconds(900))
        meter.set(key.tenant) { page(it, unplaced = listOf(lost)) }

        val e = run(key, 2003)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(store.find(key)!!.final).isFalse()
        assertThat(lastReason(key)).contains("pod ns-a/trainer-0 (pod-uid-lost) held 4 GPUs at a time the meter could not read")
    }

    @Test
    fun `a GPU class without a price is refused before any token line is written`() {
        val (from, to) = sep(7)
        val key = InvoiceKey("gpu-unpriced", from, to)
        version(2004, gpu = false)
        fake.set(key.tenant, rows(from, 3))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 2004, "1400")
        meter.set(key.tenant) { page(it, listOf(held("pod-uid-4", 1, from.plusSeconds(100), 50))) }

        val e = run(key, 2004)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(lastReason(key)).contains("GPU class nvidia.com/gpu has no price in this price version")
        assertThat(store.entryIds(key)).isEmpty()
        assertThat(fake.streamsOpened.get()).isZero()
    }

    @Test
    fun `a second run changes nothing, and the GPU rows of a final invoice are frozen`() {
        val (from, to) = sep(9)
        val key = InvoiceKey("gpu-frozen", from, to)
        version(2005)
        fake.set(key.tenant, rows(from, 2))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 2005, "1400")
        meter.set(key.tenant) { page(it, listOf(held("pod-uid-5", 1, from.plusSeconds(100), 50))) }
        assertThat(run(key, 2005).status).isEqualTo(BatchStatus.COMPLETED)
        val before = gpuLines(key.tenant) + jdbc.sql("SELECT x::text FROM invoices x WHERE tenant_id = ?").param(key.tenant).query(String::class.java).list()
        val reads = meter.reads.get()

        // The ledger has learned something since; a final invoice does not follow it.
        meter.set(key.tenant) { page(it, listOf(held("pod-uid-5", 1, from.plusSeconds(100), 5000))) }
        assertThatThrownBy { run(key, 2005) }.isInstanceOf(JobInstanceAlreadyCompleteException::class.java)

        assertThat(meter.reads.get()).isEqualTo(reads)
        assertThat(gpuLines(key.tenant) + jdbc.sql("SELECT x::text FROM invoices x WHERE tenant_id = ?").param(key.tenant).query(String::class.java).list())
            .isEqualTo(before)
        assertThatThrownBy { jdbc.sql("UPDATE invoice_gpu_lines SET namespace = 'x' WHERE tenant_id = ?").param(key.tenant).update() }
            .hasMessageContaining("is final; its GPU rows cannot change")
        assertThatThrownBy { jdbc.sql("DELETE FROM invoice_gpu_lines WHERE tenant_id = ?").param(key.tenant).update() }
            .hasMessageContaining("is final; its GPU rows cannot change")
        assertThatThrownBy { jdbc.sql("DELETE FROM invoice_gpu_ratings WHERE tenant_id = ?").param(key.tenant).update() }
            .hasMessageContaining("is final; its GPU rows cannot change")
    }

    @Test
    fun `no meter leaves the GPU figures unset, and a covered window that held nothing states zero`() {
        val (from, to) = sep(11)
        val none = InvoiceKey("gpu-none", from, to)
        val zero = InvoiceKey("gpu-zero", from, to)
        version(2006)
        fake.set(none.tenant, rows(from, 2))
        fake.set(zero.tenant, rows(from, 2))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 2006, "1400")

        // No tenant has a page yet, so no meter is configured.
        assertThat(run(none, 2006).status).isEqualTo(BatchStatus.COMPLETED)
        meter.set(zero.tenant) { page(it) }
        assertThat(run(zero, 2006).status).isEqualTo(BatchStatus.COMPLETED)

        fun figures(t: String) = jdbc.sql("SELECT gpu_nanos, gpu_usd_exact FROM invoices WHERE tenant_id = ?").param(t)
            .query { rs, _ -> rs.getObject(1) to rs.getBigDecimal(2) }.single()
        assertThat(figures(none.tenant)).isEqualTo(null to null)
        assertThat(figures(zero.tenant).first).isEqualTo(0L)
        assertThat(figures(zero.tenant).second).isEqualByComparingTo(BigDecimal.ZERO)
        mvc.get("/invoices/gpu-none?window=$from/$to") { with(httpBasic("root", "root-pw")) }.andExpect {
            status { isOk() }
            jsonPath("$.gpu") { value(null as Any?) }
        }
        mvc.get("/invoices/gpu-zero?window=$from/$to") { with(httpBasic("root", "root-pw")) }.andExpect {
            jsonPath("$.gpu.gpuSeconds") { value("0") }
            jsonPath("$.gpu.lines") { value(0) }
        }
    }

    @Test
    fun `an invoice that holds only GPU lines moves to another price version and is rated again there`() {
        val (from, to) = noRateDay(3)
        val key = InvoiceKey("gpu-moved", from, to)
        version(2007)
        version(2008, gpuPriceNanoUsd = 500_000L)
        // No token row at all, and no exchange rate, so every attempt fails after the GPU lines are written.
        fake.set(key.tenant, emptyList())
        meter.set(key.tenant) { page(it, listOf(held("pod-uid-7", 1, from.plusSeconds(100), 50))) }
        assertThat(run(key, 2007).status).isEqualTo(BatchStatus.FAILED)
        assertThat(gpuLines(key.tenant)).hasSize(1)

        // A scheduled retry follows the run's version for it, because it holds no token line.
        assertThat(store.notFinal(listOf(key.tenant), from, to)).containsExactly(key to null)

        // Without a meter nothing would rate the lines again, so the move is refused and they stay.
        assertThat(store.repin(key, 2007, 2008)).isFalse()
        meter.reset()
        val unmetered = run(key, 2008)
        assertThat(unmetered.allFailureExceptions.joinToString { it.toString() }).contains("is rated with price version 2007, not 2008")
        assertThat(gpuLines(key.tenant)).hasSize(1)
        meter.set(key.tenant) { page(it, listOf(held("pod-uid-7", 1, from.plusSeconds(100), 50))) }

        // A move whose meter then cannot be read keeps the old lines, so a run without a meter still sees that GPU time is owed.
        meter.set(key.tenant) { error("the meter is down") }
        assertThat(run(key, 2008).status).isEqualTo(BatchStatus.FAILED)
        assertThat(store.find(key)!!.priceVersion).isEqualTo(2008)
        assertThat(gpuLines(key.tenant)).hasSize(1)
        // The answer says that the GPU figures are of the version the invoice left.
        mvc.get("/invoices/gpu-moved?window=$from/$to") { with(httpBasic("root", "root-pw")) }.andExpect {
            jsonPath("$.priceVersion") { value(2008) }
            jsonPath("$.gpu.priceVersion") { value(2007) }
        }
        // The database keeps such an invoice from becoming final, whatever the job does.
        assertThatThrownBy {
            jdbc.sql("UPDATE invoices SET final = true, gpu_nanos = 50000000000, gpu_usd_exact = (SELECT usd_exact FROM invoice_gpu_ratings WHERE tenant_id = :t) WHERE tenant_id = :t")
                .param("t", key.tenant).update()
        }.hasMessageContaining("its GPU time was rated at 2007")
        meter.reset()
        val afterMove = run(key, 2008)
        assertThat(afterMove.allFailureExceptions.joinToString { it.toString() }).contains("no GPU meter is configured to rate them again")
        meter.set(key.tenant) { page(it, listOf(held("pod-uid-7", 1, from.plusSeconds(100), 50))) }

        // A run at the other version moves the invoice and rates its GPU time at that version's price.
        run(key, 2008)

        assertThat(store.find(key)!!.priceVersion).isEqualTo(2008)
        // 50 s of one GPU at 0.0005 USD per GPU-second.
        assertThat(store.gpuRating(key)!!.usdExact).isEqualByComparingTo(BigDecimal("0.025"))
    }

    @Test
    fun `a version an open invoice holds token lines at gains a GPU price and the invoice finishes, and no price is rewritten`() {
        val (from, to) = sep(21)
        val key = InvoiceKey("gpu-upgraded", from, to)
        version(2012, gpu = false)
        fake.set(key.tenant, rows(from, 2))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 2012, "1400")
        // As before GPU time was rated: no meter, token lines written, and the attempt dies at the reconciliation.
        fake.onTotals = { error("the control API is away") }
        assertThat(run(key, 2012).status).isEqualTo(BatchStatus.FAILED)
        assertThat(store.entryIds(key)).hasSize(2)
        fake.onTotals = null
        meter.set(key.tenant) { page(it, listOf(held("pod-uid-12", 1, from.plusSeconds(100), 50))) }
        assertThat(run(key, 2012).status).isEqualTo(BatchStatus.FAILED)
        assertThat(lastReason(key)).contains("has no price in this price version")

        jdbc.sql("INSERT INTO gpu_prices VALUES (2012, ?, 0.000277778)").param(gpuClass).update()

        assertThat(run(key, 2012).status).isEqualTo(BatchStatus.COMPLETED)
        assertThat(store.find(key)!!.final).isTrue()
        assertThat(store.gpuRating(key)!!.gpuNanos).isEqualTo(50_000_000_000L)
        assertThatThrownBy { jdbc.sql("UPDATE gpu_prices SET usd_per_gpu_second = 1 WHERE version = 2012").update() }
            .isInstanceOf(Exception::class.java)
        assertThatThrownBy { jdbc.sql("INSERT INTO gpu_prices VALUES (2012, ?, 1)").param(gpuClass).update() }
            .hasMessageContaining("duplicate key")
    }

    @Test
    fun `GPU lines of an earlier attempt are not made final once no meter is configured`() {
        val (from, to) = noRateDay(9)
        val key = InvoiceKey("gpu-stale", from, to)
        version(2011)
        fake.set(key.tenant, rows(from, 2))
        meter.set(key.tenant) { page(it, listOf(held("pod-uid-11", 1, from.plusSeconds(100), 50))) }
        // No exchange rate, so the first attempt fails with its GPU lines written.
        assertThat(run(key, 2011).status).isEqualTo(BatchStatus.FAILED)
        assertThat(gpuLines(key.tenant)).hasSize(1)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 2011, "1400")
        // The meter is no longer configured, and the ledger may have learned more since the lines were written.
        meter.reset()

        val e = run(key, 2011)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(e.allFailureExceptions.joinToString { it.toString() }).contains("no GPU meter is configured to rate them again")
        assertThat(store.find(key)!!.final).isFalse()
    }

    @Test
    fun `the database refuses a final invoice whose GPU figures are not the sums of its lines`() {
        val (from, to) = noRateDay(20)
        val key = InvoiceKey("gpu-sums", from, to)
        version(2009)
        fake.set(key.tenant, rows(from, 2))
        // No exchange rate, so the invoice stays open with its GPU lines.
        meter.set(key.tenant) { page(it, listOf(held("pod-uid-9", 1, from.plusSeconds(100), 50))) }
        assertThat(run(key, 2009).status).isEqualTo(BatchStatus.FAILED)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 2009, "1400")
        val rate = jdbc.sql("SELECT id FROM fx_rates WHERE version = 2009").query(Long::class.java).single()
        val finalize = """
            UPDATE invoices SET status = 'RECONCILED', final = true, requests = 2, input_tokens = 0, output_tokens = 0,
                amount_usd_exact = 0, total_usd = 0.00, fx_rate_id = ?, total_krw = 0, finalized_at = now(),
                gpu_nanos = ?, gpu_usd_exact = ?
            WHERE tenant_id = ?"""

        assertThatThrownBy { jdbc.sql(finalize).params(rate, 49_000_000_000L, BigDecimal("0.0138889"), key.tenant).update() }
            .hasMessageContaining("states GPU figures that are not the sums of its GPU lines")
        assertThatThrownBy { jdbc.sql(finalize).params(rate, null, null, key.tenant).update() }
            .hasMessageContaining("states GPU figures that are not the sums of its GPU lines")
        assertThat(store.find(key)!!.final).isFalse()
    }

    @Test
    fun `the database refuses a GPU rating whose span does not hold the window`() {
        val (from, to) = sep(17)
        val key = InvoiceKey("gpu-span", from, to)
        store.open(key, 1)
        val insert = """
            INSERT INTO invoice_gpu_ratings (tenant_id, window_from, window_to, price_version, gpu_class, covered_from_unix_nanos,
                covered_through_unix_nanos, lines, gpu_nanos, usd_exact)
            VALUES (?, ?, ?, 1, 'nvidia.com/gpu', ?, ?, 0, 0, 0)"""
        val f = from.epochSecond * 1_000_000_000L
        val t = to.epochSecond * 1_000_000_000L

        assertThatThrownBy { jdbc.sql(insert).params(key.tenant, from.atOffset(ZoneOffset.UTC), to.atOffset(ZoneOffset.UTC), f, t - 1).update() }
            .hasMessageContaining("violates check constraint")
        assertThatThrownBy { jdbc.sql(insert).params(key.tenant, from.atOffset(ZoneOffset.UTC), to.atOffset(ZoneOffset.UTC), f + 1, t).update() }
            .hasMessageContaining("violates check constraint")
        jdbc.sql(insert).params(key.tenant, from.atOffset(ZoneOffset.UTC), to.atOffset(ZoneOffset.UTC), f, t).update()
    }

    @Test
    fun `with a meter configured an invoice is not finalized without a GPU rating`() {
        val (from, to) = sep(19)
        val key = InvoiceKey("gpu-removed", from, to)
        version(2010)
        fake.set(key.tenant, rows(from, 2))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 2010, "1400")
        meter.set(key.tenant) { page(it) }
        // Another run removes the rating between the GPU step and the reconciliation.
        fake.onTotals = {
            jdbc.sql("DELETE FROM invoice_gpu_ratings WHERE tenant_id = ?").param(key.tenant).update()
        }

        val e = run(key, 2010)

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(e.allFailureExceptions.joinToString { it.toString() }).contains("has no GPU rating although a GPU meter is configured")
        assertThat(store.find(key)!!.final).isFalse()
    }
}
