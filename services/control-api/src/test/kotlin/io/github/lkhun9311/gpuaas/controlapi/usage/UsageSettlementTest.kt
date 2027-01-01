package io.github.lkhun9311.gpuaas.controlapi.usage

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.assertCode
import io.github.lkhun9311.gpuaas.controlapi.grpc.signedIn
import io.github.lkhun9311.gpuaas.controlapi.grpc.statusOf
import io.github.lkhun9311.gpuaas.controlapi.grpc.toOffsetDateTime
import io.github.lkhun9311.gpuaas.controlapi.grpc.toTimestamp
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.TenantUsage
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageServiceGrpcKt.UsageServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.getTenantUsageRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.streamUsageRecordsRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.window
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks
import io.grpc.Status
import java.time.OffsetDateTime
import java.util.UUID
import java.util.concurrent.CyclicBarrier
import java.util.concurrent.Executors
import kotlinx.coroutines.flow.toList
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.http.MediaType
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.mock.web.MockHttpServletResponse
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.context.TestPropertySource
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post
import org.springframework.transaction.support.TransactionTemplate

/**
 * An administrator's decision on a usage gap: who may make it, what it is refused for, and what a reader of the marked
 * usage is told.
 */
@AutoConfigureMockMvc
@TestPropertySource(
    properties = [
        "control-api.usage.sources[0].name=settle-gw",
        "control-api.usage.sources[0].url=http://unused.invalid",
        "control-api.usage.sources[0].token-file=/unused",
    ],
)
class UsageSettlementTest : PostgresTest() {

    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var json: ObjectMapper
    @Autowired lateinit var jdbc: JdbcClient
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate
    @Autowired lateinit var marks: IngestMarks
    @Autowired lateinit var ledger: UsageLedger
    @Autowired lateinit var grpc: GrpcServices

    /** Every test has two days of its own, because a gap of the one source holds the window of every tenant. */
    private val from = T0.plusDays(2 * days++)
    private val to = from.plusDays(1)

    @BeforeEach
    fun seed() {
        // The suite shares one database, and a source another test met would hold every window here.
        jdbc.sql("DELETE FROM usage_sources WHERE source <> ?").param(SOURCE).update()
        for (t in listOf("team-a", "team-b")) {
            if (tenants.find(t).isEmpty) {
                tx.executeWithoutResult { tenants.create(Caller("root", null, Role.ADMIN, null), t, t) }
            }
        }
        jdbc.sql("INSERT INTO ingest_cursors (source, ledger_id, last_seq) VALUES (?, 'L', 0) ON CONFLICT DO NOTHING").param(SOURCE).update()
        marks.markCaughtUp(SOURCE, T0.plusYears(1))
    }

    private fun gap(start: OffsetDateTime = from.plusHours(1), end: OffsetDateTime? = from.plusHours(2)): String =
        "gap:" + UUID.randomUUID().also { marks.recordGap(SOURCE, "gap:$it", start, end, null, "the file was replaced") }

    private fun body(vararg fields: Pair<String, Any?>): String = json.writeValueAsString(
        mapOf(
            "source" to SOURCE, "from" to from.toString(), "to" to to.toString(), "adjustment" to "1.25", "unit" to "USD",
            "reason" to "the volume was lost in the move",
        ) + fields,
    )

    private fun settle(body: String, user: String = "root", tenant: String = "team-a"): MockHttpServletResponse = mvc.perform(
        post("/api/v1/tenants/$tenant/usage/settlements").with(httpBasic(user, "$user-pw"))
            .contentType(MediaType.APPLICATION_JSON).content(body),
    ).andReturn().response

    private fun read(what: String, user: String = "root", tenant: String = "team-a", end: OffsetDateTime = to): MockHttpServletResponse = mvc.perform(
        get("/api/v1/tenants/$tenant/usage/$what").param("from", from.toString()).param("to", end.toString())
            .with(httpBasic(user, "$user-pw")),
    ).andReturn().response

    private fun MockHttpServletResponse.tree(): JsonNode = json.readTree(contentAsString)

    private fun marked(tenant: String = "team-a", start: OffsetDateTime = from, end: OffsetDateTime = to, user: String = "billing"): TenantUsage =
        InProcessGrpc(grpc).use { s ->
            val request = getTenantUsageRequest {
                tenantId = tenant
                window = window {
                    this.from = start.toTimestamp()
                    this.to = end.toTimestamp()
                }
            }
            runBlocking { UsageServiceCoroutineStub(s.channel).getTenantUsage(request, signedIn(user)) }
        }

    private fun count(table: String) = jdbc.sql("SELECT count(*) FROM $table").query(Long::class.java).single()

    /**
     * gRPC gives a tenant's own caller what REST gives it, and the usage reader the whole decision.
     *
     * Mutation that turns this red: pass true for whole in UsageGrpcService.
     */
    @Test
    fun `a tenant's own caller gets a decision and its rows without what is the platform's`() {
        val key = gap()
        assertThat(settle(body("gapKey" to key)).status).isEqualTo(201)
        val row = GatewayLedger.Row(
            1, UUID.randomUUID().toString(), UUID.randomUUID().toString(), "team-a", "m", 200, "completed", "", "engine_final",
            5, 9, 1, null, "", from.plusHours(3).toString(), from.plusHours(3).toString(), "",
        )
        ledger.append(SOURCE, "L", listOf(row))
        for (user in listOf("victor", "alice")) {
            val s = marked(user = user).settlementsList.single()
            assertThat(s.hasGap()).isTrue()
            assertThat(listOf(s.gap.source, s.gap.key, s.reason)).containsOnly("")
            assertThat(s.id).isZero()
            assertThat(s.adjustment).isEqualTo("1.25")
            val r = rows(user).single()
            assertThat(r.entryId).isEqualTo(row.entryId())
            assertThat(r.source).isEmpty()
        }
        for (user in listOf("root", "billing")) {
            assertThat(marked(user = user).settlementsList.single().reason).isNotEmpty()
            assertThat(rows(user).single().source).isEqualTo(SOURCE)
        }
    }

    private fun rows(user: String): List<UsageRecord> = InProcessGrpc(grpc).use { s ->
        val request = streamUsageRecordsRequest {
            tenantId = "team-a"
            window = window {
                this.from = this@UsageSettlementTest.from.toTimestamp()
                this.to = this@UsageSettlementTest.to.toTimestamp()
            }
        }
        runBlocking { UsageServiceCoroutineStub(s.channel).streamUsageRecords(request, signedIn(user)).toList() }
    }

    /**
     * The gap still holds ingested_through, which is what keeps a reader that knows no settlements from taking the window
     * as proven.
     *
     * Mutation that turns this red: answer settledThrough as the ingested-through time.
     */
    @Test
    fun `a settled gap still holds the proven time and is named beside the time it was settled to`() {
        val key = gap()
        val before = marked()
        assertThat(before.ingestedThrough.toOffsetDateTime("t")).isEqualTo(from.plusHours(1))
        assertThat(before.hasSettledThrough()).isFalse()
        assertThat(before.settlementsList).isEmpty()

        val answer = settle(body("gapKey" to key))
        assertThat(answer.status).isEqualTo(201)
        val id = answer.tree()["id"].asLong()

        val after = marked()
        assertThat(after.ingestedThrough).isEqualTo(before.ingestedThrough)
        assertThat(after.settledThrough.toOffsetDateTime("t")).isEqualTo(T0.plusYears(1))
        val s = after.settlementsList.single()
        assertThat(s.id).isEqualTo(id)
        assertThat(s.gap.source).isEqualTo(SOURCE)
        assertThat(s.gap.key).isEqualTo(key)
        assertThat(s.adjustment).isEqualTo("1.25")
        assertThat(s.unit).isEqualTo("USD")
        assertThat(s.reason).isEqualTo("the volume was lost in the move")
        assertThat(s.hasSettledAt()).isTrue()

        // The decision is one tenant's and one window's.
        assertThat(marked("team-b").hasSettledThrough()).isFalse()
        assertThat(marked(end = to.minusHours(1)).hasSettledThrough()).isFalse()
        // The gap is as it was recorded.
        assertThat(jdbc.sql("SELECT to_at FROM ingest_gaps WHERE gap_key = ?").param(key).query(OffsetDateTime::class.java).single())
            .isEqualTo(from.plusHours(2))
    }

    /** Mutation that turns this red: cap the settled time by no gap at all once one is settled. */
    @Test
    fun `one settled gap of two leaves the window held by the other`() {
        val first = gap()
        val second = gap(from.plusHours(5), from.plusHours(6))

        assertThat(settle(body("gapKey" to second)).status).isEqualTo(201)
        assertThat(marked().hasSettledThrough()).isFalse()
        assertThat(marked().settlementsList).isEmpty()

        assertThat(settle(body("gapKey" to first)).status).isEqualTo(201)
        assertThat(marked().settledThrough.toOffsetDateTime("t")).isEqualTo(T0.plusYears(1))
        assertThat(marked().settlementsList.map { it.gap.key }).containsExactly(second, first)

        val third = gap(from.plusHours(8), from.plusHours(9))
        assertThat(marked().settledThrough.toOffsetDateTime("t")).isEqualTo(from.plusHours(8))
        assertThat(marked().settlementsList.map { it.gap.key }).doesNotContain(third)
    }

    @Test
    fun `a decision on uncounted requests is answered without a gap and once per count`() {
        assertThat(settle(body("source" to null, "uncountedRequests" to 3, "adjustment" to "0")).status).isEqualTo(201)
        assertThat(settle(body("source" to null, "uncountedRequests" to 3)).status).isEqualTo(409)
        // A request that arrived after the first decision needs one of its own.
        assertThat(settle(body("source" to null, "uncountedRequests" to 4)).status).isEqualTo(201)

        val m = marked()
        assertThat(m.hasSettledThrough()).isFalse()
        assertThat(m.settlementsList.map { it.uncountedRequests }).containsExactly(3, 4)
        assertThat(m.settlementsList.none { it.hasGap() }).isTrue()
        assertThat(settle(body("source" to null, "uncountedRequests" to 0)).status).isEqualTo(400)
        // Mutation that turns this red: let the JSON reader cut a fraction off a whole number.
        assertThat(settle(body("source" to null, "uncountedRequests" to 5.9)).status).isEqualTo(400)
        assertThat(marked().settlementsList).hasSize(2)
    }

    /** Mutation that turns this red: drop the UNIQUE constraint on the gap from usage_settlements. */
    @Test
    fun `callers that settle the same gap at once leave one decision and one audit record`() {
        val key = gap()
        val callers = 8
        val together = CyclicBarrier(callers)
        val pool = Executors.newFixedThreadPool(callers)
        val statuses = try {
            (1..callers).map { i ->
                pool.submit<Int> {
                    together.await()
                    settle(body("gapKey" to key, "adjustment" to "$i")).status
                }
            }.map { it.get() }
        } finally {
            pool.shutdownNow()
        }

        assertThat(statuses.sorted()).isEqualTo(listOf(201) + List(callers - 1) { 409 })
        val kept = jdbc.sql("SELECT id::text FROM usage_settlements WHERE gap_key = ?").param(key).query(String::class.java).single()
        assertThat(jdbc.sql("SELECT target_id FROM audit_log WHERE action = 'usage.settle' AND detail->>'gapKey' = ?").param(key)
            .query(String::class.java).list()).containsExactly(kept)
    }

    /** Mutation that turns this red: drop audit.record from the settle. */
    @Test
    fun `the audit log says who settled what, for how much and why`() {
        val key = gap()
        assertThat(settle(body("gapKey" to key)).status).isEqualTo(201)

        val (row, detail) = jdbc.sql("SELECT actor, actor_role, tenant_id, target_type, detail::text FROM audit_log WHERE action = 'usage.settle' AND detail->>'gapKey' = ?")
            .param(key).query { r, _ -> (1..4).map(r::getString) to json.readTree(r.getString(5)) }.single()
        assertThat(row).containsExactly("root", "ADMIN", "team-a", "usage_settlement")
        assertThat(detail["source"].asText()).isEqualTo(SOURCE)
        assertThat(detail["adjustment"].asText()).isEqualTo("1.25")
        assertThat(detail["unit"].asText()).isEqualTo("USD")
        assertThat(detail["reason"].asText()).isEqualTo("the volume was lost in the move")
        assertThat(OffsetDateTime.parse(detail["from"].asText())).isEqualTo(from)
        assertThat(OffsetDateTime.parse(detail["to"].asText())).isEqualTo(to)
    }

    /** Mutation that turns this red: let canReadUsage, which its own tenant-admin and billing pass, guard the settle. */
    @Test
    fun `only an administrator settles and a tenant reads the decisions on its own usage`() {
        val key = gap()
        val decisions = count("usage_settlements")
        val audited = count("audit_log")
        for (user in listOf("alice", "victor", "bob", "billing")) {
            assertThat(settle(body("gapKey" to key), user).status).describedAs(user).isEqualTo(403)
        }
        assertThat(count("usage_settlements")).isEqualTo(decisions)
        assertThat(count("audit_log")).isEqualTo(audited)

        assertThat(settle(body("gapKey" to key)).status).isEqualTo(201)
        for (user in listOf("alice", "victor", "billing")) {
            val seen = read("settlements", user)
            assertThat(seen.status).isEqualTo(200)
            assertThat(seen.tree().single()["adjustment"].decimalValue()).isEqualByComparingTo("1.25")
            assertThat(read("gaps", user).tree()).hasSize(1)
        }
        // TenantAnswersTest has what the tenant's own accounts get of each.
        assertThat(read("settlements", "billing").tree().single()["gapKey"].asText()).isEqualTo(key)
        assertThat(read("gaps", "billing").tree().single()["key"].asText()).isEqualTo(key)
        assertThat(read("settlements", "bob").status).isEqualTo(403)
        assertThat(read("gaps", "bob").status).isEqualTo(403)
        assertThat(read("settlements", tenant = "team-b").tree()).isEmpty()
    }

    /** Mutation that turns this red: drop the check of the gap's end from the settle. */
    @Test
    fun `a gap that is still open or does not touch the window cannot be settled`() {
        val open = gap(from.plusHours(3), null)
        assertThat(settle(body("gapKey" to open)).status).isEqualTo(409)
        // Closed here, because an open gap would hold the windows of every later test.
        jdbc.sql("UPDATE ingest_gaps SET to_at = from_at + interval '1 hour' WHERE gap_key = ?").param(open).update()

        // The window is half-open, so a gap that starts at its end is the next window's.
        val next = gap(to, to.plusSeconds(1))
        assertThat(settle(body("gapKey" to next)).status).isEqualTo(400)
        assertThat(settle(body("gapKey" to "no-such-gap")).status).isEqualTo(404)
        assertThat(settle(body("gapKey" to open), tenant = "no-such-tenant").status).isEqualTo(404)
        // A gap of a gateway nobody told this service to read holds no window, so a decision on it would never be used.
        marks.recordGap("unknown-gw", "gap:unknown-$from", from, to, null, "old")
        assertThat(settle(body("source" to "unknown-gw", "gapKey" to "gap:unknown-$from")).status).isEqualTo(404)
        assertThat(marked().settlementsList).isEmpty()
    }

    @Test
    fun `a decision that is not stated in full is refused`() {
        val key = gap()
        val refused = listOf(
            "reason" to " ", "reason" to null, "reason" to "x".repeat(501), "reason" to "a\nb", "adjustment" to null, "adjustment" to "1000000.01",
            "adjustment" to "-0.01",
            "adjustment" to "0.0000000000001", "adjustment" to "1e999999999", "unit" to null, "unit" to "tokens", "from" to null, "to" to null, "source" to null,
            "uncountedRequests" to 2,
        )
        for (field in refused) {
            assertThat(settle(body("gapKey" to key, field)).status).describedAs(field.toString().take(60)).isEqualTo(400)
        }
        assertThat(settle(body()).status).isEqualTo(400)
        assertThat(marked().settlementsList).isEmpty()
        assertThat(settle(body("gapKey" to key, "adjustment" to "0.000000000001")).status).isEqualTo(201)
        assertThat(marked().settlementsList.single().adjustment).isEqualTo("0.000000000001")
    }

    /**
     * Mutation that turns this red: drop the check in UsageWindow.
     */
    @Test
    fun `a window finer than the database keeps is refused to a decision and to its readers`() {
        val key = gap()
        assertThat(settle(body("gapKey" to key, "to" to to.plusNanos(100).toString())).status).isEqualTo(400)
        assertThat(settle(body("gapKey" to key, "from" to from.plusNanos(100).toString())).status).isEqualTo(400)
        assertThat(marked().settlementsList).isEmpty()

        assertThat(settle(body("gapKey" to key)).status).isEqualTo(201)
        assertThat(marked().settlementsList).hasSize(1)
        assertCode(statusOf { marked(end = to.plusNanos(100)) }, Status.Code.INVALID_ARGUMENT)
        assertCode(statusOf { marked(start = from.plusNanos(100)) }, Status.Code.INVALID_ARGUMENT)
        for (what in listOf("gaps", "settlements")) {
            assertThat(read(what).status).describedAs(what).isEqualTo(200)
            assertThat(read(what, end = to.plusNanos(100)).status).describedAs(what).isEqualTo(400)
        }
    }

    /**
     * A file was replaced while the clock that wrote it was ahead of every clock that came after, so the gap has no length
     * and the rows lost with the file are at or after its start.
     *
     * Mutations that turn this red: hold only windows a gap ends in, in either query or in the check.
     */
    @Test
    fun `a gap of no length holds the window it starts in until it is settled, and no other`() {
        // At the end of the first of this test's days and the start of the second.
        val next = to.plusDays(1)
        val key = gap(to, to)
        assertThat(marked().ingestedThrough.toOffsetDateTime("t")).isAfter(to)
        assertThat(read("gaps").tree()).isEmpty()
        assertThat(settle(body("gapKey" to key)).status).isEqualTo(400)

        assertThat(marked(start = to, end = next).ingestedThrough.toOffsetDateTime("t")).isEqualTo(to)
        val own = body("gapKey" to key, "from" to to.toString(), "to" to next.toString())
        assertThat(settle(own).status).isEqualTo(201)
        assertThat(marked(start = to, end = next).settledThrough.toOffsetDateTime("t")).isAfter(next)
    }

    @Test
    fun `a decision is append-only in the database`() {
        val key = gap()
        assertThat(settle(body("gapKey" to key)).status).isEqualTo(201)
        for (sql in listOf("UPDATE usage_settlements SET reason = 'x'", "DELETE FROM usage_settlements", "TRUNCATE usage_settlements")) {
            assertThatThrownBy { jdbc.sql(sql).update() }.hasMessageContaining("append-only")
        }
    }

    companion object {
        const val SOURCE = "settle-gw"
        val T0: OffsetDateTime = OffsetDateTime.parse("2025-03-01T00:00:00Z")
        private var days = 0L
    }
}
