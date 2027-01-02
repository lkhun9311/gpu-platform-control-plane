package io.github.lkhun9311.gpuaas.controlapi.web

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantComputeQuery
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantDeploymentsQuery
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayLedger
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageLedger
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks
import java.time.OffsetDateTime
import java.util.UUID
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource
import org.mockito.Mockito.`when`
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.beans.factory.annotation.Qualifier
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.http.HttpMethod
import org.springframework.http.MediaType
import org.springframework.mock.web.MockHttpServletResponse
import org.springframework.security.access.prepost.PreAuthorize
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.context.TestPropertySource
import org.springframework.test.context.bean.override.mockito.MockitoBean
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.request
import org.springframework.transaction.support.TransactionTemplate
import org.springframework.web.servlet.mvc.method.annotation.RequestMappingHandlerMapping

private const val SOURCE = "answers-gw"
private const val WHY_LOST = "PLANTED why the rows are lost"
private const val WHY_SETTLED = "PLANTED why it was settled"

/** Names that only the platform's own answers may have, at any depth. */
private val PLATFORM_FIELDS = setOf(
    "createdBy", "revokedBy", "settledBy", "source", "sources", "gapKey", "gaps", "records", "caughtUp", "caughtUpAt",
    "stoppedAt", "snapshotVersion", "databaseVersion", "publishedVersion", "ledgerId", "lastSeq", "actorRole",
    "namespace", "node", "image", "storageUri",
)

/** The checks that let nobody of a tenant through. */
private val PLATFORM_CHECKS = setOf("@access.isAdmin(authentication)", "@access.canReadAudit(authentication)")

/**
 * What each role gets of every route a tenant's people reach.
 *
 * Mutations that turn this red: answer everyone as the platform in TenantAnswers; name a platform field in one of its
 * records; add a route and leave it out of ROUTES.
 */
@AutoConfigureMockMvc
@TestPropertySource(
    properties = [
        "control-api.usage.sources[0].name=$SOURCE",
        "control-api.usage.sources[0].url=http://unused.invalid",
        "control-api.usage.sources[0].token-file=/unused",
    ],
)
class TenantAnswersTest : PostgresTest() {

    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var json: ObjectMapper
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate
    @Autowired lateinit var marks: IngestMarks
    @Autowired lateinit var ledger: UsageLedger
    @Autowired @Qualifier("requestMappingHandlerMapping") lateinit var mappings: RequestMappingHandlerMapping
    @MockitoBean lateinit var deployments: TenantDeploymentsQuery
    @MockitoBean lateinit var compute: TenantComputeQuery

    /** A window of its own for every test, because a decision for a window is made once. */
    private val from: OffsetDateTime = T0.plusDays(2 * days++)
    private val window = mapOf("from" to from.toString(), "to" to from.plusDays(1).toString())
    private val requestId = "own-" + UUID.randomUUID()
    private val othersId = "others-" + UUID.randomUUID()
    private val gapKey = "gap:" + UUID.randomUUID()

    private data class Route(val name: String, val query: Map<String, String> = mapOf(), val needsTenantAdmin: Boolean = false)

    /** Every route a tenant's people reach; the first test compares it with what the service maps. */
    private val routes = listOf(
        Route("GET /api/v1/me"),
        Route("GET /api/v1/tenants"),
        Route("GET /api/v1/tenants/{tenant}"),
        Route("GET /api/v1/tenants/{tenant}/keys"),
        Route("POST /api/v1/tenants/{tenant}/keys", needsTenantAdmin = true),
        Route("POST /api/v1/tenants/{tenant}/keys/{id}/revoke", needsTenantAdmin = true),
        Route("GET /api/v1/tenants/{tenant}/usage", window),
        Route("GET /api/v1/tenants/{tenant}/usage/requests", mapOf("requestId" to requestId)),
        Route("GET /api/v1/tenants/{tenant}/usage/gaps", window),
        Route("GET /api/v1/tenants/{tenant}/usage/settlements", window),
        Route("GET /api/v1/tenants/{tenant}/audit"),
        Route("GET /api/v1/tenants/{tenant}/deployments"),
        Route("GET /api/v1/tenants/{tenant}/training-jobs"),
        Route("GET /api/v1/tenants/{tenant}/queues"),
        Route("GET /api/v1/tenants/{tenant}/quota"),
        Route("GET /api/v1/tenants/{tenant}/budget"),
    )

    @BeforeEach
    fun seed() {
        for (t in listOf("team-a", "team-b")) {
            if (tenants.find(t).isEmpty) {
                tx.executeWithoutResult { tenants.create(Caller("root", null, Role.ADMIN, null), t, t) }
            }
        }
        marks.claimSource(SOURCE, "L")
        marks.recordGap(SOURCE, gapKey, from.plusHours(1), from.plusHours(2), 7, WHY_LOST)
        ledger.append(SOURCE, "L", listOf(row(requestId, "team-a"), row(othersId, "team-b")))
        val decision = window + mapOf(
            "source" to SOURCE, "gapKey" to gapKey, "adjustment" to "0.5", "unit" to "USD", "reason" to WHY_SETTLED,
        )
        assertThat(ask("root", "POST /api/v1/tenants/team-a/usage/settlements", body = decision).status).isEqualTo(201)
        // Issued and revoked by the administrator, whose name is then in both of a key's fields for one.
        val issued = json.readTree(ask("root", "POST /api/v1/tenants/team-a/keys").contentAsString).at("/key/id").asText()
        assertThat(ask("root", "POST /api/v1/tenants/team-a/keys/$issued/revoke").status).isEqualTo(200)

        val at = from
        `when`(deployments.ofTenant("team-a")).thenReturn(
            TenantDeploymentsQuery.TenantDeploymentList(
                listOf(
                    TenantDeploymentsQuery.TenantDeployment(
                        "d", "m", TenantDeploymentsQuery.State.WAITING, 0, 1, at,
                        TenantDeploymentsQuery.Reason(TenantDeploymentsQuery.Code.NO_FREE_GPU, "waits", "wait"),
                    ),
                ),
            ),
        )
        `when`(compute.trainingJobs("team-a")).thenReturn(
            TenantComputeQuery.TrainingJobList(
                false,
                listOf(
                    TenantComputeQuery.TrainingJob(
                        "j", "q", TenantComputeQuery.JobState.WAITING, 1, 1, 1, null, 0, 0, at, null, null, null, at,
                        TenantComputeQuery.JobReason(TenantComputeQuery.JobCode.WAITING_FOR_QUOTA, "waits", "wait"),
                    ),
                ),
            ),
        )
        `when`(compute.queues("team-a")).thenReturn(
            TenantComputeQuery.TenantQueueList(
                false, listOf(TenantComputeQuery.TenantQueue("q", TenantComputeQuery.QueueState.OPEN, 1, 0, 1, null)),
            ),
        )
        `when`(compute.quota("team-a")).thenReturn(
            TenantComputeQuery.TenantQuota(
                TenantComputeQuery.QuotaState.ACTIVE, 2, 1, TenantComputeQuery.UsedFrom.NAMESPACE, null, null, null, null, null,
            ),
        )
    }

    private fun row(rid: String, tenant: String) = GatewayLedger.Row(
        1, UUID.randomUUID().toString(), rid, tenant, "m", 200, "completed", "", "engine_final", 5, 9, 1, null, "",
        from.plusHours(3).toString(), from.plusHours(3).toString(), "",
    )

    private fun ask(user: String, route: String, query: Map<String, String> = mapOf(), body: Any? = null): MockHttpServletResponse {
        val (method, path) = route.split(" ")
        val req = request(HttpMethod.valueOf(method), path).with(httpBasic(user, "$user-pw"))
        query.forEach { (k, v) -> req.param(k, v) }
        if (body != null) {
            req.contentType(MediaType.APPLICATION_JSON).content(json.writeValueAsString(body))
        }
        return mvc.perform(req).andReturn().response
    }

    private fun read(user: String, route: Route): JsonNode {
        var path = route.name.replace("{tenant}", "team-a")
        if ("{id}" in path) {
            path = path.replace("{id}", json.readTree(ask("root", "POST /api/v1/tenants/team-a/keys").contentAsString).at("/key/id").asText())
        }
        val res = ask(user, path, route.query)
        assertThat(res.status).describedAs("%s as %s: %s", route.name, user, res.contentAsString).isBetween(200, 201)
        return json.readTree(res.contentAsString)
    }

    private fun JsonNode.names(): Set<String> = fieldNames().asSequence().toSet()

    /** Every field of an answer with its value, at any depth. */
    private fun JsonNode.everyField(): List<Pair<String, JsonNode>> =
        properties().flatMap { (name, v) -> listOf(name to v) + v.everyField() } +
            (if (isArray) toList().flatMap { it.everyField() } else listOf())

    @Test
    fun `every route a tenant's people reach is in the table`() {
        val open = mappings.handlerMethods
            .filter { (_, m) -> m.beanType.packageName.startsWith("io.github.lkhun9311.gpuaas") }
            .filter { (_, m) -> m.getMethodAnnotation(PreAuthorize::class.java)?.value !in PLATFORM_CHECKS }
            .flatMap { (at, _) -> at.methodsCondition.methods.flatMap { m -> at.patternValues.map { "$m $it" } } }
        assertThat(open).containsExactlyInAnyOrderElementsOf(routes.map { it.name })
    }

    @ParameterizedTest
    @ValueSource(strings = ["victor", "alice"])
    fun `no answer to a tenant's people holds what is the platform's`(user: String) {
        for (route in routes) {
            if (route.needsTenantAdmin && user == "victor") {
                val path = route.name.replace("{tenant}", "team-a").replace("{id}", UUID.randomUUID().toString())
                assertThat(ask(user, path).status).describedAs(route.name).isEqualTo(403)
                continue
            }
            val all = read(user, route).everyField()
            assertThat(all).describedAs(route.name).isNotEmpty()
            assertThat(all.map { it.first }.filter { it in PLATFORM_FIELDS }).describedAs(route.name).isEmpty()
            // A deployment's reason is an object of this API's own words, and an administrator's is free text.
            assertThat(all.filter { it.first == "reason" && it.second.isTextual }).describedAs(route.name).isEmpty()
            assertThat(all.map { it.second.asText() }.filter { v -> v == "root" || listOf(SOURCE, gapKey, WHY_LOST, WHY_SETTLED).any { it in v } })
                .describedAs(route.name).isEmpty()
        }
    }

    /** The exact fields, so a list that came back empty or a field that went missing does not read as well kept. */
    @Test
    fun `each role gets exactly its fields of the records both read`() {
        val tenant = setOf("id", "displayName", "createdAt")
        val key = setOf("id", "tenantId", "keyPrefix", "scopes", "version", "status", "createdAt", "revokedAt")
        val entry = setOf(
            "entryId", "tenant", "model", "status", "outcome", "cutShort", "accuracy", "inputTokens", "outputTokens",
            "costUsd", "startedAt", "endedAt", "traceId", "cachedInputTokens",
        )
        val settlement = setOf("tenant", "from", "to", "uncountedRequests", "adjustment", "unit", "settledAt")
        data class Case(val route: String, val at: String, val own: Set<String>, val platform: Set<String>)
        val cases = listOf(
            Case("GET /api/v1/tenants", "/0", tenant, setOf("createdBy")),
            Case("GET /api/v1/tenants/{tenant}", "", tenant, setOf("createdBy")),
            Case("POST /api/v1/tenants/{tenant}/keys", "", setOf("key", "secret", "published"), setOf("snapshotVersion")),
            Case("POST /api/v1/tenants/{tenant}/keys", "/key", key, setOf("createdBy", "revokedBy")),
            Case("POST /api/v1/tenants/{tenant}/keys/{id}/revoke", "", setOf("key", "secret", "published"), setOf("snapshotVersion")),
            Case("POST /api/v1/tenants/{tenant}/keys/{id}/revoke", "/key", key, setOf("createdBy", "revokedBy")),
            Case("GET /api/v1/tenants/{tenant}/keys", "/0", key, setOf("createdBy", "revokedBy")),
            Case("GET /api/v1/tenants/{tenant}/usage/requests", "", setOf("requestId", "entries", "truncated"), setOf("sources")),
            Case("GET /api/v1/tenants/{tenant}/usage/requests", "/entries/0", entry, setOf("source")),
            Case("GET /api/v1/tenants/{tenant}/usage/gaps", "/0", setOf("from", "to"), setOf("source", "key", "records", "reason")),
            Case("GET /api/v1/tenants/{tenant}/usage/settlements", "/0", settlement, setOf("id", "source", "gapKey", "reason", "settledBy")),
        )
        for (c in cases) {
            val route = routes.single { it.name == c.route }
            for (user in if (route.needsTenantAdmin) listOf("alice") else listOf("victor", "alice")) {
                assertThat(read(user, route).at(c.at).names()).describedAs("%s%s as %s", c.route, c.at, user).isEqualTo(c.own)
            }
            assertThat(read("root", route).at(c.at).names()).describedAs("%s%s as root", c.route, c.at).isEqualTo(c.own + c.platform)
        }
    }

    /** Mutation that turns this red: read a row without the count as 0. */
    @Test
    fun `a cached count the engine did not send is null and a miss is 0`() {
        fun cached(rid: String, count: Long?) = with(row(rid, "team-a")) {
            GatewayLedger.Row(
                seq, entryId, requestId, tenant, model, status, outcome, cutShort, accuracy, inputTokens, outputTokens,
                contentEvents, costUSD, priceSource, startedAt, endedAt, traceId, count,
            )
        }
        val usage = Route("GET /api/v1/tenants/{tenant}/usage", window)
        val before = read("alice", usage)["cachedInput"]
        assertThat(before.names()).containsExactlyInAnyOrder("reportingRows", "silentRows", "inputTokens", "cachedTokens")
        val ids = listOf(null, 0L, 4L).associateBy { "cached-$it-" + UUID.randomUUID() }
        ledger.append(SOURCE, "L", ids.map { (rid, count) -> cached(rid, count) })
        for ((rid, count) in ids) {
            val entry = read("alice", Route("GET /api/v1/tenants/{tenant}/usage/requests", mapOf("requestId" to rid))).at("/entries/0")
            assertThat(entry["cachedInputTokens"].let { if (it.isNull) null else it.asLong() }).describedAs(rid).isEqualTo(count)
        }
        val after = read("alice", usage)["cachedInput"]
        fun grew(name: String) = after[name].asLong() - before[name].asLong(0)
        assertThat(listOf("reportingRows", "silentRows", "inputTokens", "cachedTokens").map(::grew)).containsExactly(2L, 1L, 10L, 4L)
    }

    /** Mutation that turns this red: leave the tenant out of the ledger's query. */
    @ParameterizedTest
    @ValueSource(strings = ["victor", "alice"])
    fun `an id only another tenant used answers as one nobody used`(user: String) {
        val absent = "absent-" + UUID.randomUUID()
        fun answer(id: String) = ask(user, "GET /api/v1/tenants/team-a/usage/requests", mapOf("requestId" to id))
        val others = answer(othersId)
        val nobodys = answer(absent)
        assertThat(others.status).isEqualTo(nobodys.status).isEqualTo(200)
        assertThat(others.contentAsString.replace(othersId, absent)).isEqualTo(nobodys.contentAsString)
        val whole = ask("root", "GET /api/v1/usage/requests", mapOf("requestId" to othersId)).contentAsString
        assertThat(json.readTree(whole)["entries"]).hasSize(1)
    }

    /** Mutation that turns this red: pass on what TenantAnswers does not know. */
    @Test
    fun `an answer nobody decided about is not sent to a tenant`() {
        assertThatThrownBy { TenantAnswers.forTenant(mapOf("a" to 1)) }.isInstanceOf(IllegalStateException::class.java)
        assertThatThrownBy { TenantAnswers.forTenant(null) }.isInstanceOf(IllegalStateException::class.java)
    }

    /** The account billing reads with is of no tenant and has to see what a decision was about. */
    @Test
    fun `the usage reader gets the records as they are kept`() {
        val route = routes.single { it.name.endsWith("/usage/settlements") }
        assertThat(read("billing", route).at("/0/reason").asText()).isEqualTo(WHY_SETTLED)
    }

    companion object {
        /** Years before what the other classes use, because a gap is every tenant's. */
        private val T0 = OffsetDateTime.parse("2024-03-01T00:00:00Z")
        private var days = 0L
    }
}
