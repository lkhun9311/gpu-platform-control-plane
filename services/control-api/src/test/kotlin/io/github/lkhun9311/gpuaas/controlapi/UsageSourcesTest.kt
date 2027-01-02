package io.github.lkhun9311.gpuaas.controlapi

import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties.ReplicatedSource
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties.Source
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayLedger
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayUsageClient
import io.github.lkhun9311.gpuaas.controlapi.usage.SourceConflictException
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageLedger
import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePageAppender
import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePuller
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageService
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageSettlementService
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageSourceService
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageSources
import io.github.lkhun9311.gpuaas.controlapi.usage.port.CachedInputQuery
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SettleUsageUseCase.Decision
import io.github.lkhun9311.gpuaas.controlapi.usage.port.Settlements
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SourceRegistry
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery
import io.github.lkhun9311.gpuaas.controlapi.usage.port.UsageRecordReader
import io.github.lkhun9311.gpuaas.controlapi.usage.port.UsageSourcesUseCase.Retirement
import io.micrometer.observation.ObservationRegistry
import java.math.BigDecimal
import java.nio.file.Path
import java.time.Duration
import java.time.OffsetDateTime
import java.util.UUID
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.flywaydb.core.Flyway
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.io.TempDir
import org.springframework.aop.framework.ProxyFactory
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.context.properties.bind.Binder
import org.springframework.boot.context.properties.source.MapConfigurationPropertySource
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.http.MediaType
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post
import org.springframework.transaction.annotation.AnnotationTransactionAttributeSource
import org.springframework.transaction.interceptor.TransactionInterceptor
import org.springframework.transaction.support.TransactionTemplate

/**
 * A gateway run as several replicas: each is a source of its own, and what an invoice is told when their number changes.
 */
@AutoConfigureMockMvc
class UsageSourcesTest : PostgresTest() {

    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var json: ObjectMapper
    @Autowired lateinit var jdbc: JdbcClient
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate
    @Autowired lateinit var marks: IngestMarks
    @Autowired lateinit var settlements: Settlements
    @Autowired lateinit var registry: SourceRegistry
    @Autowired lateinit var ledger: UsageLedger
    @Autowired lateinit var appender: UsagePageAppender
    @Autowired lateinit var reader: UsageRecordReader
    @Autowired lateinit var audit: AuditLog
    @Autowired lateinit var cached: CachedInputQuery
    @TempDir lateinit var tmp: Path

    private val root = Caller("root", null, Role.ADMIN, null)
    private val gw = "gw-" + UUID.randomUUID().toString().take(8)
    private val tenant = "t-" + UUID.randomUUID().toString().take(8)
    private val from = OffsetDateTime.parse("2025-06-01T00:00:00Z")

    /** The replicas that have an address now, by ordinal. */
    private val running = sortedMapOf<Int, FakeGateway>()

    @BeforeEach
    fun seed() {
        // The suite shares one database, and a source another test met would hold every window here.
        jdbc.sql("DELETE FROM usage_sources").update()
        tx.executeWithoutResult { tenants.create(root, tenant, tenant) }
    }

    @AfterEach
    fun stop() {
        running.values.forEach { it.close() }
        jdbc.sql("DELETE FROM usage_sources").update()
    }

    private fun start(vararg ordinals: Int) = ordinals.forEach { running[it] = FakeGateway().apply { now = from } }

    /** Every running replica's ledger is empty of queued rows up to [t]. */
    private fun clock(t: OffsetDateTime) = running.values.forEach { it.now = t }

    private fun ordinal(url: String) = Regex("$gw-(\\d+)").find(url)!!.groupValues[1].toInt()

    /** Pods the Service selects that are no replica, such as what is left of the Deployment before the StatefulSet. */
    private val strangers = mutableSetOf<String>()

    /** Set while the cluster's DNS answers no name, although every replica still serves. */
    private var lookupsFail = false

    /** The cluster's DNS: a name for each running replica, and all of them behind the Service. */
    private fun addresses(url: String): Set<String> =
        if (lookupsFail) setOf() else if (gw in url) setOf(ordinal(url)).filter { it in running }.map { "pod-$it" }.toSet() else running.keys.map { "pod-$it" }.toSet() + strangers

    /** The service as it is after a start with this many replicas configured. */
    private inner class Api(replicas: Int) {
        val props = ControlApiProperties(
            listOf(), ControlApiProperties.KeySnapshot(false, "ns", "s", Duration.ofHours(1)),
            ControlApiProperties.Usage(listOf(), listOf(ReplicatedSource(gw, replicas, "http://{replica}.invalid:8081", "/unused")), Duration.ofHours(1), 100),
        )
        val sources = UsageSources(props, registry, ::addresses)

        /** Runs once after a replica answered and before its page is written. */
        var answered: (() -> Unit)? = null
        val client: GatewayUsageClient = object : GatewayUsageClient(json, ObservationRegistry.NOOP) {
            override fun page(source: Source, after: Long, limit: Int): GatewayLedger.Page {
                val at = running[ordinal(source.url())] ?: error("${source.name()} has no address")
                return super.page(at.source(source.name(), tmp), after, limit).also { answered?.also { answered = null }?.invoke() }
            }
        }
        val puller = UsagePuller(props, sources, client, ledger, marks, appender)
        val usage = UsageService(tenants, ledger, puller, client, sources, reader, marks, settlements, cached)
        val settling = UsageSettlementService(tenants, marks, settlements, audit, sources)
        private val service = UsageSourceService(sources, registry, audit)

        fun through(start: OffsetDateTime, end: OffsetDateTime): OffsetDateTime? = usage.markedUsage(tenant, start, end).ingestedThrough()
        fun retire(ordinal: Int, at: OffsetDateTime?, reason: String? = "scaled down") =
            tx.execute { service.retire(root, "$gw-$ordinal", Retirement(at, reason)) }!!
        fun held() = service.sources().filter { it.holdsInvoices() }.map { it.source() }
    }

    private fun hour(h: Long) = from.plusHours(h)

    /** Mutation that turns this red: read every replica at one URL, or drop one from the expansion. */
    @Test
    fun `each replica is read as a source of its own and a window waits for the slowest`() {
        start(0, 1, 2)
        val api = Api(3)
        running.forEach { (i, g) -> g.add(tenant, 10, 10L * (i + 1), hour(1)) }
        clock(hour(3))
        running[1]!!.now = hour(2)
        api.puller.pullAll()

        assertThat(api.usage.usage(tenant, from, hour(3)).totals().requests()).isEqualTo(3)
        assertThat(api.usage.usage(tenant, from, hour(3)).totals().outputTokens()).isEqualTo(60)
        assertThat(api.through(from, hour(3))).isEqualTo(hour(2))
        assertThat(jdbc.sql("SELECT count(DISTINCT source) FROM usage_ledger WHERE tenant_id = ?").param(tenant).query(Long::class.java).single()).isEqualTo(3)

        // A second pass brings the same rows to nobody twice.
        clock(hour(4))
        api.puller.pullAll()
        assertThat(api.usage.usage(tenant, from, hour(3)).totals().requests()).isEqualTo(3)
        assertThat(api.through(from, hour(3))).isEqualTo(hour(4))
    }

    /**
     * The rows a replica wrote after its last read are on a volume nobody reads any more.
     *
     * Mutations that turn this red: hold a window by the configured sources only; retire without a gap.
     */
    @Test
    fun `a replica removed by a scale-down holds every later window until it is retired and then only the span nobody read`() {
        start(0, 1, 2)
        Api(3).puller.pullAll()
        clock(hour(2))
        Api(3).puller.pullAll()
        running[2]!!.add(tenant, 1, 1, hour(3))
        running.remove(2)!!.close()

        val api = Api(2)
        clock(hour(10))
        api.puller.pullAll()
        assertThat(api.held()).containsExactly("$gw-0", "$gw-1", "$gw-2")
        assertThat(api.through(hour(4), hour(5))).describedAs("a window after the removal").isEqualTo(hour(2))
        // What was read before the removal is complete.
        assertThat(api.through(from, hour(2))).isEqualTo(hour(2))

        val retired = api.retire(2, hour(4))
        assertThat(retired.holdsInvoices()).isFalse()
        assertThat(api.held()).containsExactly("$gw-0", "$gw-1")
        assertThat(api.through(hour(4), hour(5))).describedAs("a window after it stopped").isEqualTo(hour(10))
        assertThat(api.through(from, hour(2))).describedAs("a window read whole").isEqualTo(hour(10))
        assertThat(api.through(hour(2), hour(4))).describedAs("the window with the unread row").isEqualTo(hour(2))

        val gap = api.settling.gaps(tenant, hour(2), hour(4)).single()
        assertThat(gap.source()).isEqualTo("$gw-2")
        assertThat(gap.from()).isEqualTo(hour(2))
        assertThat(gap.to()).isEqualTo(hour(4))
        tx.executeWithoutResult {
            api.settling.settle(root, tenant, Decision(gap.source(), gap.key(), null, hour(2), hour(4), BigDecimal.ZERO, "USD", "one request"))
        }
        assertThat(api.usage.markedUsage(tenant, hour(2), hour(4)).settledThrough()).isEqualTo(hour(10))
    }

    /** Mutation that turns this red: retire a source without taking the retirement back when it is met again. */
    @Test
    fun `a replica that comes back is read from where it was and holds invoices again`() {
        start(0, 1)
        val api = Api(1)
        api.puller.pullAll()
        assertThat(api.held()).containsExactly("$gw-0", "$gw-1")
        val back = running.remove(1)!!
        api.retire(1, hour(1))
        assertThat(api.held()).containsExactly("$gw-0")

        back.add(tenant, 1, 1, hour(5))
        running[1] = back
        clock(hour(6))
        api.puller.pullAll()
        assertThat(api.held()).containsExactly("$gw-0", "$gw-1")
        assertThat(api.usage.usage(tenant, hour(4), hour(6)).totals().requests()).isEqualTo(1)

        // Its second stop is a decision of its own, with a gap of its own.
        running.remove(1)!!.close()
        api.retire(1, hour(8))
        assertThat(api.settling.gaps(tenant, hour(6), hour(8)).single().to()).isEqualTo(hour(8))
    }

    /**
     * Mutations that turn this red: read the configured replicas only; ask for one name past the count only.
     */
    @Test
    fun `replicas above the configured count are found and read although one of them has no address yet`() {
        start(0, 1, 3)
        val api = Api(1)
        running.values.forEach { it.add(tenant, 1, 1, hour(1)) }
        clock(hour(2))
        api.puller.pullAll()
        assertThat(api.usage.usage(tenant, from, hour(2)).totals().requests()).isEqualTo(3)
        assertThat(api.held()).containsExactly("$gw-0", "$gw-1", "$gw-3")
    }

    /** Mutation that turns this red: stop at the names that are always asked for. */
    @Test
    fun `a replica far above the others is found because the service has its address`() {
        start(0, 12)
        val api = Api(1)
        running.values.forEach { it.add(tenant, 1, 1, hour(1)) }
        clock(hour(2))
        api.puller.pullAll()
        assertThat(api.held()).containsExactly("$gw-0", "$gw-12")
        assertThat(api.usage.usage(tenant, from, hour(2)).totals().requests()).isEqualTo(2)
    }

    /** Mutation that turns this red: read the replicas that were found although the Service has a Pod that is none of them. */
    @Test
    fun `no invoice moves on while a pod behind the service has no name`() {
        start(0)
        val api = Api(1)
        api.puller.pullAll()
        val before = api.through(from, hour(4))
        strangers += "pod-of-the-old-deployment"
        clock(hour(5))
        assertThatThrownBy { api.puller.pullAll() }.isInstanceOf(IllegalStateException::class.java).hasMessageContaining(gw)
        assertThatThrownBy { api.usage.pull("$gw-0") }.isInstanceOf(IllegalStateException::class.java)
        assertThat(api.through(from, hour(4))).isEqualTo(before)

        strangers.clear()
        api.puller.pullAll()
        assertThat(api.through(from, hour(4))).isEqualTo(hour(5))
    }

    /**
     * A failed lookup and a Service without Pods look the same, and the configured replicas could answer again a moment later.
     *
     * Mutation that turns this red: take no address at all for a Service that has every replica found.
     */
    @Test
    fun `no invoice moves on while no name has an address although the replicas answer`() {
        start(0, 1)
        val api = Api(1)
        api.puller.pullAll()
        val before = api.through(from, hour(4))
        clock(hour(5))
        lookupsFail = true
        assertThatThrownBy { api.puller.pullAll() }.isInstanceOf(IllegalStateException::class.java).hasMessageContaining(gw)
        assertThat(api.through(from, hour(4))).isEqualTo(before)

        lookupsFail = false
        api.puller.pullAll()
        assertThat(api.through(from, hour(4))).isEqualTo(hour(5))
    }

    /**
     * The retirement closed the invoices on the span the page covers, so its rows would be usage no invoice holds.
     *
     * Mutation that turns this red: write a page without asking whether its source was retired meanwhile.
     */
    @Test
    fun `a page that was read before its replica was retired is not recorded after it`() {
        start(0, 1)
        val api = Api(1)
        api.puller.pullAll()
        running[1]!!.add(tenant, 7, 7, hour(5))
        clock(hour(6))
        api.answered = {
            running.remove(1)
            api.retire(1, hour(4))
        }
        assertThatThrownBy { api.puller.pull(api.sources.find("$gw-1").get()) }.isInstanceOf(IllegalStateException::class.java).hasMessageContaining("was retired")
        api.puller.pullAll()
        assertThat(api.usage.usage(tenant, from, hour(6)).totals().requests()).isZero()
        assertThat(api.held()).containsExactly("$gw-0")
    }

    /** Mutation that turns this red: read the source asked for without looking for new replicas. */
    @Test
    fun `reading one source by hand records a new replica first`() {
        start(0)
        val api = Api(1)
        api.puller.pullAll()
        start(1)
        clock(hour(5))
        api.usage.pull("$gw-0")
        assertThat(api.held()).containsExactly("$gw-0", "$gw-1")
        assertThat(api.through(from, hour(4))).describedAs("the new replica was never read").isNull()
    }

    /** Mutation that turns this red: meet each source as it is read rather than all of them before the first read. */
    @Test
    fun `a replica nobody configured holds the window before the others are read past it`() {
        start(0)
        val api = Api(1)
        api.puller.pullAll()
        start(1)
        running[1]!!.failAfterPages = 0
        var heldDuringTheRead: List<String>? = null
        running[0]!!.beforePage = Runnable { heldDuringTheRead = api.held() }
        clock(hour(5))
        api.puller.pullAll()
        assertThat(heldDuringTheRead).containsExactly("$gw-0", "$gw-1")
        assertThat(api.through(from, hour(4))).describedAs("the new replica was never read").isNull()
    }

    /** Mutation that turns this red: drop the transaction of markedUsage, or its isolation level. */
    @Test
    fun `a replica met while an invoice is read is not passed over`() {
        start(0)
        val api = Api(1)
        api.puller.pullAll()
        val before = api.through(from, hour(4))
        var raced = false
        // What a pull does between the read of the sources and the read of their marks, on a connection of its own.
        val racing = object : IngestMarks by marks {
            override fun ingestedThrough(sources: List<String>) = run {
                Thread { registry.meet("$gw-1"); marks.markCaughtUp("$gw-0", hour(5)); raced = true }.apply { start(); join() }
                marks.ingestedThrough(sources)
            }
        }
        val target = UsageService(tenants, ledger, api.puller, api.client, api.sources, reader, racing, settlements, cached)
        val usage = ProxyFactory(target).apply {
            addAdvice(TransactionInterceptor(tx.transactionManager!!, AnnotationTransactionAttributeSource()))
        }.proxy as TenantUsageQuery

        assertThat(usage.markedUsage(tenant, from, hour(4)).ingestedThrough()).isEqualTo(before)
        assertThat(raced).isTrue()
        assertThat(marks.caughtUp("$gw-0")).contains(hour(5))
    }

    @Test
    fun `a retirement that the evidence contradicts is refused`() {
        start(0, 1)
        running[1]!!.add(tenant, 1, 1, hour(3))
        val api = Api(1)
        api.puller.pullAll()

        assertThatThrownBy { api.retire(0, hour(4)) }.isInstanceOf(SourceConflictException::class.java).hasMessageContaining("is configured")
        assertThatThrownBy { api.retire(1, hour(4)) }.isInstanceOf(SourceConflictException::class.java).hasMessageContaining("still has an address")
        running.remove(1)!!.close()
        assertThatThrownBy { api.retire(1, hour(3)) }.isInstanceOf(SourceConflictException::class.java).hasMessageContaining("had not stopped")
        assertThatThrownBy { api.retire(1, OffsetDateTime.now().plusHours(1)) }.isInstanceOf(InvalidRequestException::class.java)
        assertThatThrownBy { api.retire(1, hour(4).plusNanos(1)) }.isInstanceOf(InvalidRequestException::class.java)
        assertThatThrownBy { api.retire(1, null) }.isInstanceOf(InvalidRequestException::class.java)
        assertThatThrownBy { api.retire(1, hour(4), " ") }.isInstanceOf(InvalidRequestException::class.java)
        assertThatThrownBy { api.retire(7, hour(4)) }.isInstanceOf(NotFoundException::class.java)
        assertThat(api.held()).containsExactly("$gw-0", "$gw-1")

        api.retire(1, hour(4))
        assertThatThrownBy { api.retire(1, hour(4)) }.isInstanceOf(SourceConflictException::class.java).hasMessageContaining("already retired")
    }

    /** Mutation that turns this red: leave an open gap open when its source is retired. */
    @Test
    fun `retiring a replica whose volume was lost ends the gap that nothing else can end`() {
        start(0, 1)
        val api = Api(1)
        api.puller.pullAll()
        clock(hour(2))
        api.puller.pullAll()
        // The new file is met and never vouches, as when the replica is removed soon after.
        running[1]!!.replaceLedger(listOf())
        running[1]!!.now = null
        running[0]!!.now = hour(9)
        api.puller.pullAll()
        running.remove(1)!!.close()
        assertThat(api.settling.gaps(tenant, hour(2), hour(4)).single().to()).isNull()

        api.retire(1, hour(4))
        assertThat(api.settling.gaps(tenant, hour(2), hour(4)).single().to()).isEqualTo(hour(4))
        assertThat(api.through(hour(4), hour(5))).isEqualTo(hour(9))
        assertThat(api.through(hour(2), hour(4))).isEqualTo(hour(2))
    }

    @Test
    fun `a configuration that would read two ledgers as one is refused at start`() {
        assertThatThrownBy { ReplicatedSource("g", 3, "http://gateway:8081", "/t") }.hasMessageContaining("{replica}")
        assertThatThrownBy {
            ControlApiProperties.Usage(listOf(Source("g-1", "http://a", "/t")), listOf(ReplicatedSource("g", 2, "http://{replica}.r:8081", "/t")), Duration.ofSeconds(1), 100)
        }.hasMessageContaining("g-1 twice")
        // Replica 2 does not run yet, and once it did this source would be read in its place.
        assertThatThrownBy {
            ControlApiProperties.Usage(listOf(Source("g-2", "http://a", "/t")), listOf(ReplicatedSource("g", 2, "http://{replica}.r:8081", "/t")), Duration.ofSeconds(1), 100)
        }.hasMessageContaining("g-2, which is a replica of g")
        // Bound as an application.yaml is, because a key the binder does not know is dropped without a word.
        val bound = Binder(MapConfigurationPropertySource(mapOf(
            "u.pull-interval" to "5s", "u.replicated-sources[0].name" to "g", "u.replicated-sources[0].replicas" to "2",
            "u.replicated-sources[0].url" to "http://{replica}.r:8081", "u.replicated-sources[0].token-file" to "/t",
        ))).bind("u", ControlApiProperties.Usage::class.java).get()
        assertThat(bound.sourceNames()).containsExactly("g-0", "g-1")
        val group = bound.replicatedSources().single()
        assertThat(group.replica(1)).isEqualTo(Source("g-1", "http://g-1.r:8081", "/t"))
        for (other in listOf("g", "g-", "g-01", "g-x", "g-1-2", "h-1")) {
            assertThat(group.replicaNamed(other)).describedAs(other).isEmpty()
        }
    }

    /** Mutation that turns this red: drop audit.record from the retirement. */
    @Test
    fun `an administrator lists the sources and retires one, and the audit log says so`() {
        registry.meet("$gw-9")
        val at = "2025-06-01T04:00:00Z"
        mvc.perform(
            post("/api/v1/usage/sources/$gw-9/retire").with(httpBasic("root", "root-pw")).contentType(MediaType.APPLICATION_JSON)
                .content("""{"stoppedAt": "$at", "reason": "scaled down"}"""),
        ).andReturn().response.let { assertThat(it.status).describedAs(it.contentAsString).isEqualTo(200) }
        val listed = json.readTree(mvc.perform(get("/api/v1/usage/sources").with(httpBasic("root", "root-pw"))).andReturn().response.contentAsString)
        assertThat(listed.single()["source"].asText()).isEqualTo("$gw-9")
        assertThat(listed.single()["holdsInvoices"].asBoolean()).isFalse()
        assertThat(OffsetDateTime.parse(listed.single()["stoppedAt"].asText())).isEqualTo(OffsetDateTime.parse(at))
        val detail = jdbc.sql("SELECT detail::text FROM audit_log WHERE action = 'usage.source.retire' AND target_id = ?").param("$gw-9").query(String::class.java).single()
        assertThat(json.readTree(detail)["reason"].asText()).isEqualTo("scaled down")
    }

    /** A source read before the upgrade holds from then on, or a gateway removed just before it would hold nothing. */
    @Test
    fun `the migration keeps every source that was read before it`() {
        val schema = "sources_" + UUID.randomUUID().toString().take(8)
        fun flyway(target: String) = Flyway.configure().dataSource(POSTGRES.jdbcUrl, POSTGRES.username, POSTGRES.password)
            .schemas(schema).locations("classpath:db/migration").target(target).load()
        flyway("8").migrate()
        jdbc.sql("INSERT INTO $schema.ingest_cursors (source, ledger_id, last_seq) VALUES ('old', 'L', 7)").update()
        jdbc.sql("INSERT INTO $schema.ingest_gaps (source, gap_key, from_at, reason) VALUES ('lost', 'k', now(), 'r')").update()
        flyway("9").migrate()
        assertThat(jdbc.sql("SELECT source FROM $schema.usage_sources WHERE stopped_at IS NULL ORDER BY source").query(String::class.java).list())
            .containsExactly("lost", "old")
        jdbc.sql("DROP SCHEMA $schema CASCADE").update()
    }
}
