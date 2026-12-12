package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import java.time.LocalDate
import java.time.LocalDateTime
import java.time.ZoneOffset
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.repository.JobExecutionAlreadyRunningException
import org.springframework.beans.factory.annotation.Autowired

class StaleExecutionTest : PostgresTest() {

    @Autowired
    lateinit var rateLauncher: RateLauncher

    @Autowired
    lateinit var store: InvoiceStore

    /**
     * Leaves the repository as a runner killed mid-step leaves it: the job and its rating step STARTED with no end,
     * the step's cursor at its last committed chunk, and the execution created [age] ago.
     */
    private fun killMidStep(params: RateParams, age: java.time.Duration): Long {
        fake.failAfter = 150
        val e = rateLauncher.launch(params)
        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        fake.reset()
        val created = LocalDateTime.now().minus(age)
        jdbc.sql("UPDATE batch_job_execution SET status = 'STARTED', exit_code = 'UNKNOWN', end_time = NULL, create_time = ? WHERE job_execution_id = ?")
            .params(created, e.id).update()
        jdbc.sql("UPDATE batch_step_execution SET status = 'STARTED', exit_code = 'EXECUTING', end_time = NULL WHERE job_execution_id = ? AND step_name = 'rateUsage'")
            .param(e.id).update()
        return e.id
    }

    @Test
    fun `an execution a dead runner left STARTED is released once no runner can own it, and the job resumes from its cursor`() {
        seedPrices()
        fake.reset()
        val (from, to) = day(16)
        val rs = rows(from, 250)
        fake.set("stale", rs)
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400")
        val params = RateParams(InvoiceKey("stale", from, to), 1)

        // Created moments ago: its runner may be alive, so it is left alone and the launch is refused as before.
        val young = killMidStep(params, java.time.Duration.ofMinutes(1))
        assertThat(rateLauncher.recoverStale(params)).isNull()
        assertThatThrownBy { rateLauncher.launch(params) }.isInstanceOf(JobExecutionAlreadyRunningException::class.java)

        // Created longer ago than stale-after (40 min, above the Pod's 30 min deadline): no runner can still own it.
        jdbc.sql("UPDATE batch_job_execution SET create_time = ? WHERE job_execution_id = ?")
            .params(LocalDateTime.now().minusHours(2), young).update()
        val e = rateLauncher.launch(params)

        assertThat(e.status).isEqualTo(BatchStatus.COMPLETED)
        val status = jdbc.sql("SELECT status FROM batch_job_execution WHERE job_execution_id = ?").param(young).query(String::class.java).single()
        assertThat(status).isEqualTo("FAILED")
        val rated = e.stepExecutions.single { it.stepName == "rateUsage" }
        // Restarted from the cursor the dead runner committed (100 rows), not from the window's start.
        assertThat(rated.readCount).isEqualTo(150)
        assertThat(store.entryIds(InvoiceKey("stale", from, to))).isEqualTo(rs.map { it.entryId }.sorted())
        assertThat(store.find(params.key)!!.final).isTrue()
    }

    /**
     * A runner that died after the invoice's finalization committed, but before Batch recorded COMPLETED, leaves a
     * final invoice under a STARTED execution.
     * Once released, the restart finds the invoice final at the same price version and ends COMPLETED, reading no row
     * and touching no line, rather than failing on the final invoice for ever.
     */
    @Test
    fun `a runner that died after finalizing leaves a job that completes on its restart without touching the invoice`() {
        seedPrices()
        fake.reset()
        val (from, to) = day(17)
        fake.set("died-final", rows(from, 120))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400")
        val params = RateParams(InvoiceKey("died-final", from, to), 1)
        val done = rateLauncher.launch(params)
        assertThat(done.status).isEqualTo(BatchStatus.COMPLETED)
        val before = store.find(params.key)!!
        val lines = store.entryIds(params.key)
        jdbc.sql("UPDATE batch_job_execution SET status = 'STARTED', exit_code = 'UNKNOWN', end_time = NULL, create_time = ? WHERE job_execution_id = ?")
            .params(LocalDateTime.now().minusHours(2), done.id).update()
        jdbc.sql("UPDATE batch_step_execution SET status = 'STARTED', exit_code = 'EXECUTING', end_time = NULL WHERE job_execution_id = ? AND step_name = 'reconcileInvoice'")
            .param(done.id).update()
        fake.reset()

        val e = rateLauncher.launch(params)

        assertThat(e.status).isEqualTo(BatchStatus.COMPLETED)
        assertThat(e.stepExecutions.map { it.stepName }).containsExactly("openInvoice")
        assertThat(fake.streamsOpened.get()).isZero()
        assertThat(store.find(params.key)).isEqualTo(before)
        assertThat(store.entryIds(params.key)).isEqualTo(lines)
        val released = jdbc.sql("SELECT status FROM batch_job_execution WHERE job_execution_id = ?").param(done.id).query(String::class.java).single()
        assertThat(released).isEqualTo("FAILED")
    }

    /** A final invoice at another price version is still refused, not taken as done. */
    @Test
    fun `a final invoice at another price version is refused rather than taken as done`() {
        seedPrices()
        fake.reset()
        val (from, to) = day(18)
        fake.set("other-version", rows(from, 10))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400")
        assertThat(rateLauncher.launch(RateParams(InvoiceKey("other-version", from, to), 1)).status).isEqualTo(BatchStatus.COMPLETED)
        if (jdbc.sql("SELECT count(*) FROM token_price_versions WHERE version = 2").query(Long::class.java).single() == 0L) {
            jdbc.sql("INSERT INTO token_price_versions (version, description) VALUES (2, 'second test prices')").update()
            jdbc.sql("INSERT INTO token_prices VALUES (2, ?, 1, 1)").param(QWEN).update()
        }

        val e = rateLauncher.launch(RateParams(InvoiceKey("other-version", from, to), 2))

        assertThat(e.status).isEqualTo(BatchStatus.FAILED)
        assertThat(e.stepExecutions.map { it.stepName }).containsExactly("openInvoice")
        assertThat(e.stepExecutions.single().failureExceptions.single()).isInstanceOf(InvoiceNotOpenException::class.java)
    }
}
