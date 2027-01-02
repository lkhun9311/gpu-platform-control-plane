package io.github.lkhun9311.gpuaas.controlapi.tenant

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.tenant.port.TenantBudgetUseCase
import java.util.concurrent.CompletableFuture
import java.util.concurrent.TimeUnit
import java.util.concurrent.TimeoutException
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.CsvSource
import org.junit.jupiter.params.provider.ValueSource
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.http.MediaType
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.put
import org.springframework.transaction.support.TransactionTemplate

/**
 * A tenant's monthly budget: who reads it, who sets it and what is refused as one.
 *
 * Mutations that turn this red: let canReadTenant ignore the tenant; let a tenant-admin set a budget; record no audit entry.
 */
@AutoConfigureMockMvc
class TenantBudgetTest : PostgresTest() {

    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var json: ObjectMapper
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var budgets: TenantBudgetUseCase
    @Autowired lateinit var tx: TransactionTemplate
    @Autowired lateinit var jdbc: JdbcClient

    @BeforeEach
    fun seed() {
        for (t in listOf("team-a", "team-b")) {
            if (tenants.find(t).isEmpty) {
                tx.executeWithoutResult { tenants.create(Caller("root", null, Role.ADMIN, null), t, t) }
            }
        }
        jdbc.sql("DELETE FROM tenant_budgets").update()
    }

    private fun read(user: String, tenant: String = "team-a"): Pair<Int, JsonNode> {
        val res = mvc.perform(get("/api/v1/tenants/$tenant/budget").with(httpBasic(user, "$user-pw"))).andReturn().response
        return res.status to json.readTree(res.contentAsString)
    }

    private fun set(user: String, body: String, tenant: String = "team-a"): Int = mvc.perform(
        put("/api/v1/tenants/$tenant/budget").with(httpBasic(user, "$user-pw")).contentType(MediaType.APPLICATION_JSON).content(body),
    ).andReturn().response.status

    private fun changes(): List<String> =
        jdbc.sql("SELECT detail->>'monthlyUsd' FROM audit_log WHERE action = 'budget.set' ORDER BY id").query(String::class.java).list()

    @Test
    fun `no budget is null and a set one reads back in cents`() {
        val (status, none) = read("alice")
        assertThat(status).isEqualTo(200)
        assertThat(none["monthlyUsd"].isNull && none["setAt"].isNull).isTrue()
        val before = changes().size
        assertThat(set("root", """{"monthlyUsd": 500.5}""")).isEqualTo(200)
        assertThat(set("root", """{"monthlyUsd": "750"}""")).isEqualTo(200)
        for (user in listOf("alice", "victor", "root")) {
            assertThat(read(user).second["monthlyUsd"].decimalValue()).describedAs(user).isEqualByComparingTo("750")
        }
        assertThat(read("root", "team-b").second["monthlyUsd"].isNull).isTrue()
        assertThat(set("root", """{"monthlyUsd": null}""")).isEqualTo(200)
        assertThat(read("alice").second["monthlyUsd"].isNull).isTrue()
        assertThat(changes().drop(before)).containsExactly("500.50", "750.00", "")
    }

    // Without a budget there is no row of one to lock, and the removal would read back and log the other administrator's amount.
    // Mutation that turns this red: hold nothing in set().
    @Test
    fun `a change waits for one that is not finished, also when there is no budget`() {
        val other = tx.execute {
            assertThat(budgets.set(Caller("root", null, Role.ADMIN, null), "team-a", null).monthlyUsd()).isNull()
            CompletableFuture.supplyAsync { set("root", """{"monthlyUsd": 500}""") }.also {
                assertThatThrownBy { it.get(1, TimeUnit.SECONDS) }.isInstanceOf(TimeoutException::class.java)
            }
        }!!
        assertThat(other.get(30, TimeUnit.SECONDS)).isEqualTo(200)
        assertThat(read("root").second["monthlyUsd"].decimalValue()).isEqualByComparingTo("500")
    }

    @ParameterizedTest
    @CsvSource("alice,team-b", "victor,team-b", "alice,no-such-tenant", "billing,team-a")
    fun `nobody reads a budget that is not its own tenant's`(user: String, tenant: String) {
        assertThat(set("root", """{"monthlyUsd": 9}""", "team-b")).isEqualTo(200)
        val (status, body) = read(user, tenant)
        assertThat(status).isEqualTo(403)
        assertThat(body.has("monthlyUsd")).isFalse()
    }

    @ParameterizedTest
    @ValueSource(strings = ["alice", "victor", "billing"])
    fun `only an administrator sets a budget`(user: String) {
        val before = changes().size
        assertThat(set(user, """{"monthlyUsd": 9}""")).isEqualTo(403)
        assertThat(read("root").second["monthlyUsd"].isNull).isTrue()
        assertThat(changes()).hasSize(before)
    }

    @ParameterizedTest
    @ValueSource(strings = ["0", "-1", "0.001", "1.001", "1000000000.01", "1e999999", "1e-999999", "\"much\"", "\"\"", "\"  \"", "\"null\"", "\" null \"", "[]", "{}"])
    fun `an amount that is no budget is refused and changes nothing`(amount: String) {
        assertThat(set("root", """{"monthlyUsd": 9}""")).isEqualTo(200)
        val before = changes().size
        assertThat(set("root", """{"monthlyUsd": $amount}""")).isEqualTo(400)
        assertThat(read("root").second["monthlyUsd"].decimalValue()).isEqualByComparingTo("9")
        assertThat(changes()).hasSize(before)
    }

    @ParameterizedTest
    @ValueSource(strings = ["{}", """{"monthlyUSD": 5}""", "null", ""])
    fun `a body that does not name the budget takes none away`(body: String) {
        assertThat(set("root", """{"monthlyUsd": 9}""")).isEqualTo(200)
        val before = changes().size
        assertThat(set("root", body)).isEqualTo(400)
        assertThat(read("root").second["monthlyUsd"].decimalValue()).isEqualByComparingTo("9")
        assertThat(changes()).hasSize(before)
    }

    @Test
    fun `a tenant nobody made has no budget to read or set`() {
        assertThat(read("root", "no-such-tenant").first).isEqualTo(404)
        assertThat(set("root", """{"monthlyUsd": 9}""", "no-such-tenant")).isEqualTo(404)
    }
}
