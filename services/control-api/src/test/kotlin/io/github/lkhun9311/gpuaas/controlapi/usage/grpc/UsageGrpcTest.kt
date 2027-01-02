package io.github.lkhun9311.gpuaas.controlapi.usage.grpc

import io.github.lkhun9311.gpuaas.controlapi.grpc.DomainCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.assertCode
import io.github.lkhun9311.gpuaas.controlapi.grpc.signedIn
import io.github.lkhun9311.gpuaas.controlapi.grpc.statusOf
import io.github.lkhun9311.gpuaas.controlapi.grpc.toOffsetDateTime
import io.github.lkhun9311.gpuaas.controlapi.grpc.toTimestamp
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery
import io.github.lkhun9311.gpuaas.controlapi.usage.port.CachedInputQuery
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks
import io.github.lkhun9311.gpuaas.controlapi.usage.port.Settlements
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SourceRegistry
import io.github.lkhun9311.gpuaas.controlapi.usage.port.UsageRecordReader
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayUsageClient
import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePosition
import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePuller
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageRecord as LedgerRow
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageService
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageSources
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageWindow
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcProperties
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamPosition
import java.time.Duration
import java.util.concurrent.atomic.AtomicInteger
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Timeout
import org.springframework.jdbc.core.simple.JdbcClient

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
    @Autowired lateinit var marks: IngestMarks
    @Autowired lateinit var settlements: Settlements
    @Autowired lateinit var registry: SourceRegistry
    @Autowired lateinit var jdbc: JdbcClient
    @Autowired lateinit var puller: UsagePuller
    @Autowired lateinit var gatewayClient: GatewayUsageClient
    @Autowired lateinit var reader: UsageRecordReader
    @Autowired lateinit var cached: CachedInputQuery

    private lateinit var server: InProcessGrpc
    private lateinit var stub: UsageServiceCoroutineStub

    /** A tenant of this test alone, so rows other tests append never enter its totals. */
    private val tenant = "grpc-" + UUID.randomUUID().toString().substring(0, 8)

    @BeforeEach
    fun start() {
        // The suite shares one database, and a source another test met would hold every window here.
        jdbc.sql("DELETE FROM usage_sources").update()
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
                signedIn("root"),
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
                signedIn("root"),
            )
        }
        assertThat(g.requests).isEqualTo(2)
        assertThat(g.hasCostUsd()).isFalse()
    }

    /** Pages smaller than the row count, over rows sharing end times, still yield every row once and in order. */
    @Test
    fun theStreamYieldsEveryRowOnceAcrossPages() {
        val rows = append(11, priced = true)
        val small = UsageGrpcService(usage, access, calls, Duration.ofMinutes(5), pageSize = 2)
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
                    signedIn("root"),
                ).toList()
            }
            assertThat(got.map { it.entryId }).containsExactlyInAnyOrderElementsOf(rows.map { it.entryId() })
            val keys = got.map { it.endedAt.toOffsetDateTime("test") to it.entryId }
            assertThat(keys).isEqualTo(keys.sortedWith(compareBy({ it.first }, { it.second })))
            assertThat(got.sumOf { it.inputTokens }).isEqualTo(rows.sumOf { it.inputTokens() })
        }
    }

    /**
     * A stream given a position sends only the rows after it in the server's own order, and reads no earlier row from
     * the ledger, so a resumed reader pays for what is left rather than for the window.
     *
     * Mutation that turns this red: ignore request.after and start every stream at the window's start.
     */
    @Test
    fun aStreamGivenAPositionReadsOnlyTheRowsAfterIt() {
        append(11, priced = true)
        val counting = CountingUsage(usage)
        val small = UsageGrpcService(counting, access, calls, Duration.ofMinutes(5), pageSize = 2)
        InProcessGrpc(GrpcServices(listOf(small), grpc.auth)).use { s ->
            val client = UsageServiceCoroutineStub(s.channel)
            val all = runBlocking { client.streamUsageRecords(streamOf(tenant), signedIn("root")).toList() }
            // Rows 3 to 5 share one end time, so the position, row 4, falls inside a group of equal end times.
            val at = all[3]
            assertThat(all[2].endedAt).isEqualTo(at.endedAt).isEqualTo(all[4].endedAt)
            counting.rowsRead.set(0)
            val rest = runBlocking {
                client.streamUsageRecords(
                    streamOf(tenant).toBuilder()
                        .setAfter(StreamPosition.newBuilder().setEndedAt(at.endedAt).setEntryId(at.entryId))
                        .build(),
                    signedIn("root"),
                ).toList()
            }
            assertThat(rest.map { it.entryId }).isEqualTo(all.drop(4).map { it.entryId })
            assertThat(counting.rowsRead.get()).isEqualTo(7)
        }
    }

    @Test
    fun aPositionWithoutAnEndTimeIsInvalidArgument() {
        val req = streamOf(tenant).toBuilder().setAfter(StreamPosition.newBuilder().setEntryId("x")).build()
        assertCode(
            statusOf { runBlocking { stub.streamUsageRecords(req, signedIn("root")).toList() } },
            Status.Code.INVALID_ARGUMENT,
        )
    }

    /**
     * A stream with no client deadline ends at the server's own stream cap, DEADLINE_EXCEEDED, and the rows of every
     * page read before the cap reach the client ahead of the status.
     * The page source never runs out, so only the cap can end the call.
     *
     * Mutation that turns this red: drop the stream cap, so the call runs until the test's own timeout.
     */
    @Test
    @Timeout(30)
    fun aStreamWithNoDeadlineEndsAtTheServersCapAfterTheRowsSent() {
        val slow = SlowPages(pageSize = 3, perPage = Duration.ofMillis(300))
        val cap = Duration.ofMillis(1000)
        val service = UsageGrpcService(slow, access, calls, cap, pageSize = 3)
        InProcessGrpc(GrpcServices(listOf(service), grpc.auth)).use { s ->
            val got = ArrayList<io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord>()
            val started = System.nanoTime()
            val status = statusOf {
                runBlocking {
                    UsageServiceCoroutineStub(s.channel).streamUsageRecords(streamOf(tenant), signedIn("root"))
                        .collect { got += it }
                }
            }
            val elapsed = Duration.ofNanos(System.nanoTime() - started)
            assertCode(status, Status.Code.DEADLINE_EXCEEDED)
            assertThat(status.description).contains("stream limit")
            // Each page takes 300 ms against a 1000 ms cap, so at least two whole pages were read and sent.
            assertThat(got.size).isGreaterThanOrEqualTo(6)
            // Every row sent is from a whole page, in the order served; the page that crossed the cap, if one did, was
            // read but not sent.
            assertThat(got.size % 3).isZero()
            assertThat(got.map { it.entryId }).isEqualTo((0 until got.size).map { "slow-%05d".format(it) })
            assertThat(slow.pages.get() * 3 - got.size).isIn(0, 3)
            assertThat(elapsed).isLessThan(cap.plus(DomainCalls.GRACE).plusSeconds(2))
        }
    }

    /**
     * Each streamed row carries the accuracy the ledger stored for it, so billing can tell an engine-counted row from a
     * lower bound or a row with no count at all.
     *
     * Mutation that turns this red: drop accuracy from the reader's SELECT or from toProto, and every row streams as "".
     */
    @Test
    fun aStreamedRowCarriesTheAccuracyTheLedgerStored() {
        val kinds = listOf("engine_final", "engine_partial", "estimated", "unknown")
        val rows = kinds.mapIndexed { i, a ->
            GatewayLedger.Row(i + 1L, UUID.randomUUID().toString(), "rid-acc-$i", tenant, "m", 200, "completed", "", a,
                if (a.startsWith("engine")) 10 else 0, if (a.startsWith("engine")) 3 else 0, 0, null, "",
                T0.plusSeconds(i.toLong()).minusSeconds(1).toString(), T0.plusSeconds(i.toLong()).toString())
        }
        ledger.append("grpc-acc-$tenant", "L", rows)

        val got = runBlocking { stub.streamUsageRecords(streamOf(tenant), signedIn("root")).toList() }

        assertThat(got.associate { it.entryId to it.accuracy }).isEqualTo(rows.associate { it.entryId() to it.accuracy() })
    }

    /**
     * Each streamed row carries the trace id the ledger stored, so a billing run can follow the row to its request's trace.
     *
     * Mutation that turns this red: drop trace_id from the reader's SELECT or from toProto.
     */
    @Test
    fun aStreamedRowCarriesTheTraceIdTheLedgerStored() {
        val traces = listOf("4bf92f3577b34da6a3ce929d0e0e4736", "")
        val rows = traces.mapIndexed { i, t ->
            GatewayLedger.Row(i + 1L, UUID.randomUUID().toString(), "rid-tr-$i", tenant, "m", 200, "completed", "",
                "engine_final", 10, 3, 0, null, "", T0.plusSeconds(i.toLong()).minusSeconds(1).toString(),
                T0.plusSeconds(i.toLong()).toString(), t)
        }
        ledger.append("grpc-trace-$tenant", "L", rows)

        val got = runBlocking { stub.streamUsageRecords(streamOf(tenant), signedIn("root")).toList() }

        assertThat(got.associate { it.entryId to it.traceId }).isEqualTo(rows.associate { it.entryId() to it.traceId() })
    }

    @Test
    fun aStreamCapShorterThanThePageCapIsRefusedAtStartup() {
        assertThatThrownBy { GrpcProperties(maxCallDuration = Duration.ofSeconds(10), maxStreamDuration = Duration.ofSeconds(5)) }
            .hasMessageContaining("max-stream-duration")
    }

    /**
     * The billing account reads totals and rows of every tenant over gRPC, as its role is for.
     * PermissionTest holds what the same account is refused.
     */
    @Test
    fun theUsageReaderReadsEveryTenantsUsage() {
        append(3, priced = true)
        for (t in listOf(tenant, "team-b")) {
            val totals = runBlocking { stub.getTenantUsage(getTenantUsageRequest { tenantId = t }, signedIn("billing")) }
            assertThat(totals.tenantId).isEqualTo(t)
        }
        val rows = runBlocking { stub.streamUsageRecords(streamOf(tenant), signedIn("billing")).toList() }
        assertThat(rows).hasSize(3)
    }

    /**
     * Totals carry the completeness mark: unset while a configured source has never caught up, then the earliest
     * source's mark.
     *
     * Mutation that turns this red: answer the latest mark rather than the earliest.
     */
    @Test
    fun totalsCarryTheEarliestCaughtUpMarkOfTheConfiguredSources() {
        val a = "mk-a-" + UUID.randomUUID()
        val b = "mk-b-" + UUID.randomUUID()
        val service = UsageGrpcService(usageOver(listOf(a, b)), access, calls, Duration.ofMinutes(5))
        InProcessGrpc(GrpcServices(listOf(service), grpc.auth)).use { s ->
            val client = UsageServiceCoroutineStub(s.channel)
            fun mark() = runBlocking { client.getTenantUsage(getTenantUsageRequest { tenantId = tenant }, signedIn("root")) }

            assertThat(mark().hasIngestedThrough()).isFalse()
            for (src in listOf(a, b)) {
                jdbc.sql("INSERT INTO ingest_cursors (source, ledger_id, last_seq) VALUES (?, 'L', 0)").param(src).update()
            }
            marks.markCaughtUp(a, T0.plusHours(3))
            assertThat(mark().hasIngestedThrough()).isFalse()
            marks.markCaughtUp(b, T0.plusHours(2))
            assertThat(mark().ingestedThrough.toOffsetDateTime("test")).isEqualTo(T0.plusHours(2))
        }
        // The suite's own context configures no source, so it never claims completeness.
        assertThat(runBlocking { stub.getTenantUsage(getTenantUsageRequest { tenantId = tenant }, signedIn("root")) }.hasIngestedThrough())
            .isFalse()
    }

    /**
     * The use cases join the call's transaction, so the isolation level a use case asks for itself is not applied
     * there, and the call's own level is what its statements run at.
     *
     * Mutation that turns this red: build the template of the gRPC calls without an isolation level.
     */
    @Test
    fun `a call on the gRPC port reads from one snapshot`() {
        val seen = runBlocking {
            calls.run {
                jdbc.sql("SHOW transaction_isolation").query(String::class.java).single() to
                    jdbc.sql("SHOW transaction_read_only").query(String::class.java).single()
            }
        }
        assertThat(seen).isEqualTo("repeatable read" to "on")
    }

    /**
     * A window that overlaps a gap is complete only up to the gap's start, so billing, which refuses to finalize a
     * window whose ingested-through time is before its end, keeps that invoice open; a window clear of every gap keeps
     * the plain mark.
     * An open gap, whose source has not vouched again, overlaps every window after its start.
     *
     * Mutation that turns this red: return the mark without consulting the gaps.
     */
    @Test
    fun aGapOverlappingTheWindowCapsItsMark() {
        val a = "gp-" + UUID.randomUUID()
        val q = usageOver(listOf(a))
        jdbc.sql("INSERT INTO ingest_cursors (source, ledger_id, last_seq) VALUES (?, 'L', 0)").param(a).update()
        marks.markCaughtUp(a, T0.plusHours(3))
        marks.recordGap(a, "k1", T0.plusHours(1), T0.plusHours(2), 4L, "test")
        fun through(from: OffsetDateTime, to: OffsetDateTime) = q.markedUsage(tenant, from, to).ingestedThrough()

        assertThat(through(T0, T0.plusMinutes(90))).isEqualTo(T0.plusHours(1))
        assertThat(through(T0.plusMinutes(30), T0.plusMinutes(70))).isEqualTo(T0.plusHours(1))
        assertThat(through(T0.plusHours(2), T0.plusMinutes(150))).isEqualTo(T0.plusHours(3))
        assertThat(through(T0, T0.plusMinutes(59))).isEqualTo(T0.plusHours(3))

        marks.recordGap(a, "k2", T0.plusMinutes(160), null, null, "test")
        assertThat(through(T0.plusMinutes(170), T0.plusMinutes(175))).isEqualTo(T0.plusMinutes(160))
    }

    private fun usageOver(sources: List<String>): TenantUsageQuery {
        val p = ControlApiProperties(
            listOf(),
            ControlApiProperties.KeySnapshot(false, "ns", "s", Duration.ofHours(1)),
            ControlApiProperties.Usage(sources.map { ControlApiProperties.Source(it, "http://unused.invalid", "/unused") }, listOf(), Duration.ofHours(1), 100),
        )
        return UsageService(tenants, ledger, puller, gatewayClient, UsageSources(p, registry) { setOf() }, reader, marks, settlements, cached)
    }

    private fun streamOf(t: String) = streamUsageRecordsRequest {
        tenantId = t
        window = window {
            from = T0.minusHours(1).toTimestamp()
            to = T0.plusHours(1).toTimestamp()
        }
    }

    @Test
    fun anotherTenantsUsageIsPermissionDenied() {
        val req = getTenantUsageRequest { tenantId = "team-b" }
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req, signedIn("alice")) } }, Status.Code.PERMISSION_DENIED)
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req, signedIn("victor")) } }, Status.Code.PERMISSION_DENIED)
        val stream = streamUsageRecordsRequest { tenantId = "team-b" }
        assertCode(
            statusOf { runBlocking { stub.streamUsageRecords(stream, signedIn("alice")).toList() } },
            Status.Code.PERMISSION_DENIED,
        )
    }

    @Test
    fun anUnknownTenantIsNotFound() {
        val req = getTenantUsageRequest { tenantId = "no-such-tenant" }
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req, signedIn("root")) } }, Status.Code.NOT_FOUND)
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
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req, signedIn("root")) } }, Status.Code.INVALID_ARGUMENT)
        val rest = mvc.perform(
            get("/api/v1/tenants/$tenant/usage").param("from", from.toString()).param("to", to.toString())
                .with(httpBasic("root", "root-pw")),
        ).andReturn().response.status
        assertThat(rest).isEqualTo(400)
    }

    private fun restStatus(from: OffsetDateTime, to: OffsetDateTime): Int = mvc.perform(
        get("/api/v1/tenants/$tenant/usage").param("from", from.toString()).param("to", to.toString())
            .with(httpBasic("root", "root-pw")),
    ).andReturn().response.status

    private fun rowsBetween(from: OffsetDateTime, to: OffsetDateTime) = runBlocking {
        val request = streamUsageRecordsRequest {
            tenantId = tenant
            window = window {
                this.from = from.toTimestamp()
                this.to = to.toTimestamp()
            }
        }
        stub.streamUsageRecords(request, signedIn("root")).toList()
    }

    private fun totalsBetween(from: OffsetDateTime, to: OffsetDateTime) = runBlocking {
        val request = getTenantUsageRequest {
            tenantId = tenant
            window = window {
                this.from = from.toTimestamp()
                this.to = to.toTimestamp()
            }
        }
        stub.getTenantUsage(request, signedIn("root"))
    }

    /**
     * Postgres rounds a bound to the microsecond, so a window that starts 100 ns after a row would count that row.
     *
     * Mutation that turns this red: drop the check in UsageWindow.
     */
    @Test
    fun aWindowFinerThanAMicrosecondIsRefusedOnBothFrontEnds() {
        // Two rows, both ending at T0.
        append(2, priced = false)
        val hourBefore = T0.minusHours(1)
        val hourAfter = T0.plusHours(1)
        for ((from, to) in listOf(T0.plusNanos(100) to hourAfter, hourBefore to T0.plusNanos(100))) {
            assertThat(restStatus(from, to)).describedAs("REST $from $to").isEqualTo(400)
            assertCode(statusOf { totalsBetween(from, to) }, Status.Code.INVALID_ARGUMENT)
            assertCode(statusOf { rowsBetween(from, to) }, Status.Code.INVALID_ARGUMENT)
        }
        // The exact microsecond is answered, and answered right: the start is in the window and the end is not.
        val next = T0.plusNanos(1_000)
        for ((window, rows) in listOf((T0 to hourAfter) to 2, (next to hourAfter) to 0, (hourBefore to T0) to 0, (hourBefore to next) to 2)) {
            assertThat(restStatus(window.first, window.second)).isEqualTo(200)
            assertThat(totalsBetween(window.first, window.second).requests).describedAs("$window").isEqualTo(rows.toLong())
            assertThat(rowsBetween(window.first, window.second)).hasSize(rows)
        }
    }

    /**
     * The caller did not choose the clock's digits, so a bound this service makes is cut to what the database keeps.
     *
     * Mutation that turns this red: take the time as the clock gives it.
     */
    @Test
    fun aWindowTheServiceMakesIsWholeMicroseconds() {
        // The clock ends on a whole microsecond one time in a thousand, so one answer could be right by chance.
        repeat(5) {
            val u = usage.usage(tenant, null, null)
            assertThat(listOf(u.from().nano % 1_000, u.to().nano % 1_000)).containsOnly(0)
        }
    }

    /**
     * A finer resume position would be rounded to another place in the order, so rows would be sent twice or left out.
     *
     * Mutation that turns this red: drop the check in UsagePosition.
     */
    @Test
    fun aPositionFinerThanAMicrosecondIsInvalidArgument() {
        append(4, priced = false)
        fun after(at: OffsetDateTime) = streamOf(tenant).toBuilder()
            .setAfter(StreamPosition.newBuilder().setEndedAt(at.toTimestamp())).build()
        val status = statusOf { runBlocking { stub.streamUsageRecords(after(T0.plusNanos(100)), signedIn("root")).toList() } }
        assertCode(status, Status.Code.INVALID_ARGUMENT)
        // Rows three and four end a second after the first two.
        val rest = runBlocking { stub.streamUsageRecords(after(T0.plusNanos(1_000)), signedIn("root")).toList() }
        assertThat(rest).hasSize(2)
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
        val status = statusOf { runBlocking { stub.getTenantUsage(req, signedIn("root")) } }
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
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req, signedIn("root")) } }, Status.Code.INVALID_ARGUMENT)
        val stream = streamUsageRecordsRequest {
            tenantId = tenant
            window = window { to = bad }
        }
        assertCode(
            statusOf { runBlocking { stub.streamUsageRecords(stream, signedIn("root")).toList() } },
            Status.Code.INVALID_ARGUMENT,
        )
    }

    @Test
    fun aUsageCallWithoutCredentialsIsUnauthenticated() {
        val req = getTenantUsageRequest { tenantId = tenant }
        assertCode(statusOf { runBlocking { stub.getTenantUsage(req) } }, Status.Code.UNAUTHENTICATED)
    }

    /** Counts the rows the ledger hands the stream, which is the server's reading work. */
    class CountingUsage(private val inner: TenantUsageQuery) : TenantUsageQuery by inner {
        val rowsRead = AtomicInteger()

        override fun records(tenant: String, window: UsageWindow, after: UsagePosition?, limit: Int): List<LedgerRow> =
            inner.records(tenant, window, after, limit).also { rowsRead.addAndGet(it.size) }
    }

    /** A page source that never runs out and takes a fixed time per page, like a slow ledger with no end in sight. */
    class SlowPages(private val pageSize: Int, private val perPage: Duration) : TenantUsageQuery {
        val pages = AtomicInteger()

        override fun usage(tenant: String, from: OffsetDateTime?, to: OffsetDateTime?) = error("not used")

        override fun markedUsage(tenant: String, from: OffsetDateTime?, to: OffsetDateTime?) = error("not used")

        override fun records(tenant: String, window: UsageWindow, after: UsagePosition?, limit: Int): List<LedgerRow> {
            Thread.sleep(perPage.toMillis())
            val first = pages.getAndIncrement() * pageSize
            return (first until first + pageSize).map {
                LedgerRow("slow-%05d".format(it), "s", "r", "m", 200, "completed", "engine_final", 1, 1, null, T0, T0.plusSeconds(it.toLong()))
            }
        }
    }

    companion object {
        val ROOT = Caller("root", null, Role.ADMIN, null)
        val T0: OffsetDateTime = OffsetDateTime.of(2026, 11, 20, 10, 0, 0, 0, ZoneOffset.UTC)
    }
}
