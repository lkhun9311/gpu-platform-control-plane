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
}
