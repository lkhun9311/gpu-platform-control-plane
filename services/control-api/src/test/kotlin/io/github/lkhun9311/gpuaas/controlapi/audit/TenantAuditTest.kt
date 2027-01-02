package io.github.lkhun9311.gpuaas.controlapi.audit

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.audit.port.AuditPagesQuery
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import java.nio.file.Files
import java.nio.file.Path
import java.util.UUID
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get
import org.springframework.transaction.support.TransactionTemplate

/**
 * A tenant's people read their own part of the audit log, in fields that name nobody else, from a place that new entries
 * do not move.
 *
 * Mutations that turn this red: let a tenant role read no AUDIT, or ask canReadTenantAudit about no tenant; return the
 * log's own id for the position; show an administrator's name; name the deployment of a call that never read one.
 */
@AutoConfigureMockMvc
class TenantAuditTest : PostgresTest() {

    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var audit: AuditLog
    @Autowired lateinit var pages: AuditPagesQuery
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate
    @Autowired lateinit var json: ObjectMapper

    private val root = Caller("root", null, Role.ADMIN, null)
    private val alice = Caller("alice", null, Role.TENANT_ADMIN, "team-a")

    @BeforeEach
    fun tenants() {
        listOf("team-a", "team-b").filter { tenants.find(it).isEmpty }.forEach(::create)
    }

    private fun create(id: String) = tx.executeWithoutResult { tenants.create(root, id, id) }

    /** A tenant of its own, because every test class shares one log. */
    private fun fresh(): String = "audit-${UUID.randomUUID().toString().take(8)}".also(::create)

    private fun record(tenant: String?, action: String, target: String, detail: Map<String, *> = emptyMap<String, Any>(), actor: Caller = root) =
        tx.executeWithoutResult { audit.record(actor, action, tenant, "x", target, detail) }

    private fun read(user: String, path: String): Pair<Int, JsonNode> {
        val res = mvc.perform(get(path).with(httpBasic(user, "$user-pw"))).andReturn().response
        return res.status to json.readTree(res.contentAsString.ifEmpty { "null" })
    }

    @ParameterizedTest
    @ValueSource(strings = ["alice", "victor", "root"])
    fun aTenantsPeopleAndAnAdministratorReadItsEntries(user: String) {
        val key = UUID.randomUUID().toString()
        record("team-a", "key.revoke", key, actor = alice)
        val (status, body) = read(user, "/api/v1/tenants/team-a/audit?limit=1")
        assertThat(status).isEqualTo(200)
        assertThat(body.at("/entries/0/target").asText()).isEqualTo(key)
        assertThat(body.at("/entries/0/actorKind").asText()).isEqualTo(if (user == "alice") "YOU" else "MEMBER")
    }

    @Test
    fun anUnknownTenantIsNotFoundForAnAdministrator() {
        assertThat(read("root", "/api/v1/tenants/no-such-tenant/audit").first).isEqualTo(404)
    }

    /** Each value below is something an entry of team-a holds and its people must not read. */
    @Test
    fun noEntryNamesAnotherTenantANamespaceOrAnAdministrator() {
        val refused = mapOf(
            "uid" to null, "namespace" to "serving-b", "name" to "secret-b", "kind" to "CREATE", "effect" to "NOT_APPLIED",
            "to" to mapOf("releaseId" to "release-b", "storageUri" to "s3://bucket-b/m"), "code" to "PERMISSION_DENIED",
        )
        val applied = mapOf(
            "uid" to "uid-a", "namespace" to "serving-a", "name" to "chat", "kind" to "CREATE", "effect" to "APPLIED",
            "to" to mapOf("releaseId" to "v12", "storageUri" to "s3://bucket-a/m", "image" to "registry.internal/engine"), "code" to "OK",
        )
        val member = Caller("https://issuer.internal/id/ABC#system:serviceaccount:serving-b:deployer", null, Role.TENANT_ADMIN, "team-a")
        record("team-a", "key.issue", "key-1", mapOf("scopes" to listOf("inference"), "snapshotVersion" to 987654321))
        record(
            "team-a", "usage.settle", "17",
            mapOf(
                "from" to "2026-11-01T00:00Z", "to" to "2026-11-02T00:00Z", "source" to "gateway-2", "gapKey" to "before:4f1c",
                "adjustment" to "1.25", "unit" to "USD", "reason" to "team-b filled the disk of node-7",
            ),
        )
        record("team-a", "budget.set", "team-a", mapOf("monthlyUsd" to ""))
        record("team-a", "budget.set", "team-a", mapOf("monthlyUsd" to "500.50"))
        record("team-a", "release.intent", "serving-a/chat", applied, member)
        record("team-a", "release.unsettled", "serving-a/chat", applied + mapOf("attempt" to UUID.randomUUID()), member)
        record("team-a", "release.outcome", "serving-b/secret-b", refused + mapOf("attempt" to UUID.randomUUID()), member)
        record("team-a", "release.outcome", "serving-a/chat", applied + mapOf("attempt" to UUID.randomUUID()), member)
        val (_, body) = read("victor", "/api/v1/tenants/team-a/audit?limit=6")
        val shown = body["entries"].map { e -> listOf("action", "actorKind", "actor", "target", "detail").map { e[it].textValue() } }
        assertThat(shown).containsExactly(
            listOf("release.outcome", "MEMBER", "service account deployer", "chat", "Release v12: applied."),
            listOf("release.outcome", "MEMBER", "service account deployer", null, "Release: refused, and nothing was changed."),
            listOf("budget.set", "ADMINISTRATOR", null, null, "Set the monthly budget to 500.50 USD."),
            listOf("budget.set", "ADMINISTRATOR", null, null, "Took the monthly budget away."),
            listOf("usage.settle", "ADMINISTRATOR", null, null,"Added 1.25 USD for 2026-11-01T00:00Z to 2026-11-02T00:00Z."),
            listOf("key.issue", "ADMINISTRATOR", null, "key-1", "For inference."),
        )
        assertThat(body["entries"][0].fieldNames().asSequence().toList())
            .containsExactlyInAnyOrder("position", "at", "action", "actorKind", "actor", "target", "detail")
        assertThat(body.toString()).doesNotContain(
            "-b", "serving", "root", "987654321", "issuer", "node-7", "gateway-2", "bucket", "registry", "uid", "PERMISSION",
        )
    }

    /** The log's ids count every tenant's entries, so their gaps would show that others are at work. */
    @Test
    fun aPositionCountsTheTenantsOwnEntriesOnly() {
        val tenant = fresh()
        val other = fresh()
        repeat(3) {
            record(tenant, "key.revoke", "k$it")
            record(other, "key.revoke", "o$it")
        }
        assertThat(pages.ofTenant(alice, tenant, null, 10).entries().map { it.position() to it.target() })
            .containsExactly(4L to "k2", 3L to "k1", 2L to "k0", 1L to null)
    }

    @Test
    fun aReaderPagingBackSeesEachEntryOnceWhileNewOnesArrive() {
        val tenant = fresh()
        repeat(6) { record(tenant, "key.revoke", "k$it") }
        val seen = mutableListOf<String?>()
        var before: Long? = null
        var reads = 0
        do {
            val page = pages.ofTenant(alice, tenant, before, 3)
            seen += page.entries().map { it.target() }
            before = page.next()
            // Hidden entries arrive as well, and must not move the cursor either.
            record(tenant, "key.revoke", "late")
            record(tenant, "release.intent", "late")
            reads++
        } while (before != null)
        assertThat(seen).containsExactly("k5", "k4", "k3", "k2", "k1", "k0", null)
        assertThat(reads).isEqualTo(3)
    }

    @Test
    fun aPageThatEndsWithTheLogNamesNoNext() {
        val tenant = fresh()
        record(tenant, "key.revoke", "k")
        val whole: Long? = pages.ofTenant(alice, tenant, null, 2).next()
        val part: Long? = pages.ofTenant(alice, tenant, null, 1).next()
        assertThat(listOf(whole, part)).containsExactly(null, 2L)
        // A cursor from nowhere is below nothing and hides nothing.
        assertThat(pages.ofTenant(alice, tenant, 9_000_000, 5).entries()).hasSize(2)
        assertThat(pages.ofTenant(alice, tenant, 1, 5).entries()).isEmpty()
    }

    @ParameterizedTest
    @ValueSource(strings = ["limit=0", "limit=201", "before=0", "before=-1", "before=x"])
    fun aCursorOrLimitOutOfRangeIsRefused(query: String) {
        assertThat(read("victor", "/api/v1/tenants/team-a/audit?$query").first).isEqualTo(400)
        assertThat(read("root", "/api/v1/audit/recent?$query").first).isEqualTo(400)
    }

    @Test
    fun anAdministratorReadsTheWholeLogNewestFirst() {
        val a = fresh()
        val b = fresh()
        val (_, first) = read("root", "/api/v1/audit/recent?limit=1")
        assertThat(first["entries"].map { it["tenantId"].asText() }).containsExactly(b)
        val (_, second) = read("root", "/api/v1/audit/recent?limit=1&before=${first["next"].asLong()}")
        assertThat(second["entries"].map { it["tenantId"].asText() to it["actor"].asText() }).containsExactly(a to "root")
    }

    /** An action nobody decided about would be missing from the tenant's log without a sign of it. */
    @Test
    fun everyRecordedActionIsShownOrLeftOutOnPurpose() {
        val hidden = setOf("release.intent", "release.unsettled", "usage.source.retire")
        val call = Regex("""(?:audit\.record\([^;]{0,80}?|\brecord\(\s*)"([a-z]+(?:\.[a-z]+)+)"""")
        val recorded = Files.walk(Path.of("src/main")).use { files ->
            files.filter { it.toString().endsWith(".java") || it.toString().endsWith(".kt") }.toList()
        }.flatMap { f -> call.findAll(Files.readString(f)).map { it.groupValues[1] } }.toSet()
        assertThat(recorded).containsExactlyInAnyOrderElementsOf(AuditPagesService.SHOWN + hidden)
    }
}
