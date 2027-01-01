package io.github.lkhun9311.gpuaas.billing.web

import io.github.lkhun9311.gpuaas.billing.PostgresTest
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import java.sql.DriverManager
import org.junit.jupiter.api.Test
import org.mockito.Mockito.doAnswer
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.context.bean.override.mockito.MockitoSpyBean
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.get

/** One answer is of one moment, whatever a rating run commits while the answer is being read. */
@AutoConfigureMockMvc
class InvoiceSnapshotTest : PostgresTest() {

    @Autowired
    lateinit var mvc: MockMvc

    @MockitoSpyBean
    lateinit var store: InvoiceStore

    private val key = day(25).let { (from, to) -> InvoiceKey("team-snapshot", from, to) }

    // Mutations that turn it red: drop @Transactional from invoice(); read at the default isolation.
    @Test
    fun `a rating that commits during the read does not mix with the one before it`() {
        seedPrices()
        jdbc.sql(
            """
            INSERT INTO invoices (tenant_id, window_from, window_to, price_version)
            VALUES ('${key.tenant}', '${key.from}', '${key.to}', 1)""",
        ).update()
        rate("0.001")
        doAnswer {
            // The rating is read by now and its lines are not.
            rate("0.002")
            it.callRealMethod()
        }.`when`(store).gpuEvidenceSubtotals(key)

        fun answered(usd: String) = mvc.get("/invoices/${key.tenant}?window=${key.from}/${key.to}") { with(httpBasic("root", "root-pw")) }.andExpect {
            status { isOk() }
            jsonPath("$.gpu.amountUsdExact") { value(usd) }
            jsonPath("$.gpu.byEvidence[0].amountUsdExact") { value(usd) }
        }
        answered("0.010")
        // The next read starts after that commit, so it has the new rating whole.
        answered("0.020")
    }

    /** Ten GPU-seconds at [perSecond], committed on a connection of its own as a rating run would. */
    private fun rate(perSecond: String) {
        val (tenant, from, to) = Triple(key.tenant, key.from, key.to)
        val start = from.epochSecond * 1_000_000_000
        DriverManager.getConnection(POSTGRES.jdbcUrl, POSTGRES.username, POSTGRES.password).use { c ->
            c.autoCommit = false
            c.createStatement().use { s ->
                s.execute("DELETE FROM invoice_gpu_lines WHERE tenant_id = '$tenant'")
                s.execute("DELETE FROM invoice_gpu_ratings WHERE tenant_id = '$tenant'")
                s.execute(
                    """
                    INSERT INTO invoice_gpu_ratings (tenant_id, window_from, window_to, price_version, gpu_class,
                        covered_from_unix_nanos, covered_through_unix_nanos, lines, gpu_nanos, usd_exact)
                    VALUES ('$tenant', '$from', '$to', 1, 'l40s', $start, ${to.epochSecond * 1_000_000_000}, 1, 10000000000, 10 * $perSecond)""",
                )
                s.execute(
                    """
                    INSERT INTO invoice_gpu_lines (tenant_id, window_from, window_to, pod_uid, namespace, pod_name, gpu_class, gpus,
                        held_from_unix_nanos, held_to_unix_nanos, gpu_nanos, evidence, ledger_state, start_incomplete,
                        policy_changed, usd_per_gpu_second, usd)
                    VALUES ('$tenant', '$from', '$to', 'u-1', 'ns', 'p', 'l40s', 1, $start, ${start + 10_000_000_000}, 10000000000,
                        'observed', 'observed', false, false, $perSecond, 10 * $perSecond)""",
                )
            }
            c.commit()
        }
    }
}
