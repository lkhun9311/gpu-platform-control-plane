package io.github.lkhun9311.gpuaas.controlapi.usage.grpc

import io.github.lkhun9311.gpuaas.controlapi.grpc.DomainCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.assertCode
import io.github.lkhun9311.gpuaas.controlapi.grpc.basic
import io.github.lkhun9311.gpuaas.controlapi.grpc.statusOf
import io.github.lkhun9311.gpuaas.controlapi.grpc.toOffsetDateTime
import io.github.lkhun9311.gpuaas.controlapi.grpc.toTimestamp
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery

import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageServiceGrpcKt.UsageServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.getTenantUsageRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.streamUsageRecordsRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.window
import io.github.lkhun9311.gpuaas.controlapi.security.Access
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayLedger
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageLedger
import com.google.protobuf.Timestamp
import com.google.protobuf.util.Timestamps
import io.grpc.Status
import java.math.BigDecimal
import java.time.OffsetDateTime
import java.time.ZoneOffset
import java.util.UUID
import kotlinx.coroutines.flow.toList
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get
import org.springframework.transaction.support.TransactionTemplate

/**
 * UsageService over an in-process server, against the suite's Postgres.
 *
 * Mutations that turn this red: map InvalidRequestException to anything but INVALID_ARGUMENT in toStatus, or page
 * the stream by ended_at alone.
 */
@AutoConfigureMockMvc
class UsageGrpcTest : PostgresTest() {

    @Autowired lateinit var grpc: GrpcServices
    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var json: ObjectMapper
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var ledger: UsageLedger
    @Autowired lateinit var tx: TransactionTemplate
    @Autowired lateinit var access: Access
    @Autowired lateinit var usage: TenantUsageQuery
    @Autowired lateinit var calls: DomainCalls

    private lateinit var server: InProcessGrpc
    private lateinit var stub: UsageServiceCoroutineStub

    /** A tenant of this test alone, so rows other tests append never enter its totals. */
    private val tenant = "grpc-" + UUID.randomUUID().toString().substring(0, 8)

    @BeforeEach
    fun start() {
        tx.executeWithoutResult { tenants.create(ROOT, tenant, tenant) }
        if (tenants.find("team-b").isEmpty) {
            tx.executeWithoutResult { tenants.create(ROOT, "team-b", "team-b") }
        }
        server = InProcessGrpc(grpc)
        stub = UsageServiceCoroutineStub(server.channel)
    }

    @AfterEach
    fun stop() = server.close()

    private fun append(n: Int, priced: Boolean): List<GatewayLedger.Row> {
        // Several rows share one end time, so a stream paged by end time alone would skip or repeat some.
        val rows = (1..n).map { i ->
            GatewayLedger.Row(i.toLong(), UUID.randomUUID().toString(), "rid-$i", tenant, "m", 200, "completed", "",
                "engine_final", 10L * i, 3L * i, 0, if (priced) BigDecimal("0.000123456789") else null, "",
                T0.plusSeconds((i / 3).toLong()).minusSeconds(1).toString(), T0.plusSeconds((i / 3).toLong()).toString())
        }
        ledger.append("grpc-test-$tenant", "L", rows)
        return rows
    }

    /** GetTenantUsage answers what GET /api/v1/tenants/{t}/usage answers for the same tenant and window. */
    @Test
    fun totalsMatchTheRestAnswerForTheSameWindow() {
        append(7, priced = true)
        val from = T0.minusHours(1)
        val to = T0.plusHours(1)
        val g = runBlocking {
            stub.getTenantUsage(
                getTenantUsageRequest {
                    tenantId = tenant
                    window = window {
                        this.from = from.toTimestamp()
                        this.to = to.toTimestamp()
                    }
                },
                basic("root"),
            )
        }
        val rest = json.readTree(
            mvc.perform(
                get("/api/v1/tenants/$tenant/usage").param("from", from.toString()).param("to", to.toString())
                    .with(httpBasic("root", "root-pw")),
            ).andReturn().response.contentAsString,
        )
        val totals = rest["totals"]
        assertThat(g.requests).isEqualTo(totals["requests"].asLong()).isEqualTo(7)
        assertThat(g.inputTokens).isEqualTo(totals["inputTokens"].asLong())
        assertThat(g.outputTokens).isEqualTo(totals["outputTokens"].asLong())
        assertThat(BigDecimal(g.costUsd)).isEqualByComparingTo(totals["costUsd"].decimalValue())
        assertThat(g.from.toOffsetDateTime("test")).isEqualTo(OffsetDateTime.parse(rest["from"].asText()))
        assertThat(g.to.toOffsetDateTime("test")).isEqualTo(OffsetDateTime.parse(rest["to"].asText()))
    }

    /** No priced row leaves the cost unset, as REST answers null, rather than claiming a cost of zero. */
    @Test
    fun anUnpricedWindowHasNoCost() {
        append(2, priced = false)
        val g = runBlocking {
            stub.getTenantUsage(
                getTenantUsageRequest {
                    tenantId = tenant
                    window = window {
                        from = T0.minusHours(1).toTimestamp()
                        to = T0.plusHours(1).toTimestamp()
                    }
                },
                basic("root"),
            )
        }
        assertThat(g.requests).isEqualTo(2)
        assertThat(g.hasCostUsd()).isFalse()
    }

    /** Pages smaller than the row count, over rows sharing end times, still yield every row once and in order. */
    @Test
    fun theStreamYieldsEveryRowOnceAcrossPages() {
        val rows = append(11, priced = true)
        val small = UsageGrpcService(usage, access, calls, pageSize = 2)
        InProcessGrpc(GrpcServices(listOf(small), grpc.auth)).use { s ->
            val got = runBlocking {
                UsageServiceCoroutineStub(s.channel).streamUsageRecords(
                    streamUsageRecordsRequest {
                        tenantId = tenant
                        window = window {
                            from = T0.minusHours(1).toTimestamp()
                            to = T0.plusHours(1).toTimestamp()
                        }
                    },
                    basic("root"),
                ).toList()
            }
            assertThat(got.map { it.entryId }).containsExactlyInAnyOrderElementsOf(rows.map { it.entryId() })
            val keys = got.map { it.endedAt.toOffsetDateTime("test") to it.entryId }
            assertThat(keys).isEqualTo(keys.sortedWith(compareBy({ it.first }, { it.second })))
            assertThat(got.sumOf { it.inputTokens }).isEqualTo(rows.sumOf { it.inputTokens() })
        }
    }

    @Test
    fun anotherTenantsUsageIsPermissionDenied() {
        val req = getTenantUsageRequest { tenantId = "team-b" }
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req, basic("alice")) } }, Status.Code.PERMISSION_DENIED)
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req, basic("victor")) } }, Status.Code.PERMISSION_DENIED)
        val stream = streamUsageRecordsRequest { tenantId = "team-b" }
        assertCode(
            statusOf { runBlocking { stub.streamUsageRecords(stream, basic("alice")).toList() } },
            Status.Code.PERMISSION_DENIED,
        )
    }

    @Test
    fun anUnknownTenantIsNotFound() {
        val req = getTenantUsageRequest { tenantId = "no-such-tenant" }
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req, basic("root")) } }, Status.Code.NOT_FOUND)
    }

    /** A window REST refuses with 400 is INVALID_ARGUMENT here, because both read the one rule in UsageWindow. */
    @Test
    fun aWindowRestRefusesIsInvalidArgument() {
        val from = T0
        val to = T0.plusDays(32)
        val req = getTenantUsageRequest {
            tenantId = tenant
            window = window {
                this.from = from.toTimestamp()
                this.to = to.toTimestamp()
            }
        }
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req, basic("root")) } }, Status.Code.INVALID_ARGUMENT)
        val rest = mvc.perform(
            get("/api/v1/tenants/$tenant/usage").param("from", from.toString()).param("to", to.toString())
                .with(httpBasic("root", "root-pw")),
        ).andReturn().response.status
        assertThat(rest).isEqualTo(400)
    }

    /** Nanos of a whole second or more are refused, not carried into the seconds as if the caller meant them. */
    @Test
    fun anOutOfRangeNanosIsInvalidArgument() {
        val bad = Timestamp.newBuilder().setSeconds(T0.toEpochSecond()).setNanos(1_000_000_000).build()
        val req = getTenantUsageRequest {
            tenantId = tenant
            window = window {
                from = T0.minusHours(1).toTimestamp()
                to = bad
            }
        }
        val status = statusOf { runBlocking { stub.getTenantUsage(req, basic("root")) } }
        assertCode(status, Status.Code.INVALID_ARGUMENT)
        assertThat(status.description).contains("window.to")
    }

    /**
     * A second past 9999-12-31 is refused on both RPCs, rather than read as a year Java can hold.
     * The window's start is left unset, so the 31-day rule cannot be what refuses it.
     */
    @Test
    fun anOutOfRangeSecondIsInvalidArgument() {
        val bad = Timestamp.newBuilder().setSeconds(Timestamps.MAX_VALUE.seconds + 1).build()
        val req = getTenantUsageRequest {
            tenantId = tenant
            window = window { to = bad }
        }
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req, basic("root")) } }, Status.Code.INVALID_ARGUMENT)
        val stream = streamUsageRecordsRequest {
            tenantId = tenant
            window = window { to = bad }
        }
        assertCode(
            statusOf { runBlocking { stub.streamUsageRecords(stream, basic("root")).toList() } },
            Status.Code.INVALID_ARGUMENT,
        )
    }

    @Test
    fun aUsageCallWithoutCredentialsIsUnauthenticated() {
        val req = getTenantUsageRequest { tenantId = tenant }
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req) } }, Status.Code.UNAUTHENTICATED)
    }

    companion object {
        val ROOT = Caller("root", null, Role.ADMIN, null)
        val T0: OffsetDateTime = OffsetDateTime.of(2026, 11, 20, 10, 0, 0, 0, ZoneOffset.UTC)
    }
}
