package io.github.lkhun9311.gpuaas.billing.web

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.batch.RateParams
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import java.time.LocalDate
import java.time.ZoneOffset
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.Job
import org.springframework.batch.core.launch.JobLauncher
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.get

@AutoConfigureMockMvc
class InvoiceApiTest : PostgresTest() {

    @Autowired
    lateinit var mvc: MockMvc

    @Autowired
    lateinit var launcher: JobLauncher

    @Autowired
    lateinit var rateUsageJob: Job

    private val window = "2026-11-25T00:00:00Z/2026-11-26T00:00:00Z"

    @BeforeEach
    fun invoice() {
        seedPrices()
        fake.reset()
        val (from, to) = day(25)
        if (jdbc.sql("SELECT count(*) FROM invoices WHERE tenant_id = 'team-a'").query(Long::class.java).single() > 0) {
            return
        }
        fake.set("team-a", rows(from, 30))
        seedRate(LocalDate.ofInstant(from, ZoneOffset.UTC), 1, "1400")
        val e = launcher.run(rateUsageJob, RateParams(InvoiceKey("team-a", from, to), 1).toJobParameters())
        assertThat(e.status).isEqualTo(BatchStatus.COMPLETED)
    }

    @Test
    fun `no credentials is 401`() {
        mvc.get("/invoices/team-a?window=$window").andExpect { status { isUnauthorized() } }
    }

    @Test
    fun `another tenant's invoice is 403, not an empty answer`() {
        mvc.get("/invoices/team-a?window=$window") { with(httpBasic("bob", "bob-pw")) }.andExpect { status { isForbidden() } }
    }

    @Test
    fun `the tenant's own invoice is answered with money as decimal strings`() {
        mvc.get("/invoices/team-a?window=$window") { with(httpBasic("alice", "alice-pw")) }.andExpect {
            status { isOk() }
            jsonPath("$.status") { value("RECONCILED") }
            jsonPath("$.final") { value(true) }
            jsonPath("$.requests") { value(30) }
            jsonPath("$.totalUsd") { isString() }
            jsonPath("$.totalKrw") { isString() }
            jsonPath("$.vatIncluded") { value(false) }
            jsonPath("$.fx.source") { value("test-source") }
            jsonPath("$.byModel.length()") { value(2) }
        }
    }

    @Test
    fun `an admin reads any tenant and an absent invoice is 404`() {
        mvc.get("/invoices/team-a?window=$window") { with(httpBasic("root", "root-pw")) }.andExpect { status { isOk() } }
        mvc.get("/invoices/team-b?window=$window") { with(httpBasic("root", "root-pw")) }.andExpect { status { isNotFound() } }
    }

    @Test
    fun `one entry is answered with its line and whether its invoice is final`() {
        mvc.get("/invoices/team-a/entries/e-00003") { with(httpBasic("root", "root-pw")) }.andExpect {
            status { isOk() }
            jsonPath("$.line.inputTokens") { value(1111) }
            jsonPath("$.line.amountUsdExact") { isString() }
            jsonPath("$.invoice.status") { value("RECONCILED") }
            jsonPath("$.invoice.final") { value(true) }
        }
    }

    @Test
    fun `an entry with no line is an answer that names the invoice its end falls in`() {
        mvc.get("/invoices/team-a/entries/absent?endedAt=2026-11-25T10:00:00Z") { with(httpBasic("root", "root-pw")) }.andExpect {
            status { isOk() }
            jsonPath("$.line") { value(null) }
            jsonPath("$.invoice.final") { value(true) }
        }
        mvc.get("/invoices/team-a/entries/absent?endedAt=2026-11-26T00:00:00Z") { with(httpBasic("root", "root-pw")) }.andExpect {
            status { isOk() }
            jsonPath("$.invoice") { value(null) }
        }
    }

    @Test
    fun `another tenant's entry is 403`() {
        mvc.get("/invoices/team-a/entries/e-00003") { with(httpBasic("bob", "bob-pw")) }.andExpect { status { isForbidden() } }
    }
}
