package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.header;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import java.util.stream.Stream;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.Arguments;
import org.junit.jupiter.params.provider.CsvSource;
import org.junit.jupiter.params.provider.MethodSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.http.MediaType;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.request.MockHttpServletRequestBuilder;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * Every role is refused what it must not do, and a refused change leaves no key and no audit entry behind.
 *
 * <p>Mutation that turns this red: make {@code Access.canManageKeys} ignore the tenant, or let a viewer manage keys,
 * or let {@code Access.canRead} answer for a usage-reader as {@code canReadUsage} does.
 */
@AutoConfigureMockMvc
class PermissionTest extends PostgresTest {

    @Autowired MockMvc mvc;
    @Autowired TenantService tenants;
    @Autowired JdbcClient jdbc;
    @Autowired TransactionTemplate tx;
    @Autowired ObjectMapper json;

    static final Caller ROOT = new Caller("root", null, Role.ADMIN, null);

    @BeforeEach
    void tenants() {
        for (String t : new String[] {"team-a", "team-b"}) {
            if (tenants.find(t).isEmpty()) {
                tx.executeWithoutResult(s -> tenants.create(ROOT, t, t));
            }
        }
    }

    static Stream<Arguments> refused() {
        String someKey = "/api/v1/tenants/team-a/keys/00000000-0000-0000-0000-000000000001/revoke";
        return Stream.of(
                // tenant-admin: no tenant creation, nothing of another tenant, no admin views.
                Arguments.of("alice", post("/api/v1/tenants").content("{\"id\":\"t-x\",\"displayName\":\"x\"}")),
                Arguments.of("alice", post("/api/v1/tenants/team-b/keys")),
                Arguments.of("alice", get("/api/v1/tenants/team-b/keys")),
                Arguments.of("alice", get("/api/v1/tenants/team-b/usage")),
                Arguments.of("alice", get("/api/v1/tenants/team-b")),
                Arguments.of("alice", get("/api/v1/audit")),
                Arguments.of("alice", get("/api/v1/audit/recent")),
                Arguments.of("alice", get("/api/v1/tenants/team-b/audit")),
                Arguments.of("alice", get("/api/v1/tenants/team-b/deployments")),
                // A tenant that does not exist is refused as one that does.
                Arguments.of("alice", get("/api/v1/tenants/no-such-tenant/audit")),
                Arguments.of("alice", get("/api/v1/tenants/no-such-tenant/deployments")),
                Arguments.of("alice", get("/api/v1/tenants/team-b/training-jobs")),
                Arguments.of("alice", get("/api/v1/tenants/team-b/queues")),
                Arguments.of("alice", get("/api/v1/tenants/team-b/quota")),
                Arguments.of("alice", get("/api/v1/tenants/no-such-tenant/quota")),
                // The refusal comes before the one of a parameter, so it says nothing of the tenant either.
                Arguments.of("alice", get("/api/v1/tenants/team-b/quota").param("tenant", "team-a")),
                Arguments.of("alice", get("/api/v1/key-snapshot")),
                Arguments.of("alice", post("/api/v1/key-snapshot/publish")),
                Arguments.of("alice", get("/api/v1/usage/reconciliation").param("source", "gw")),
                Arguments.of("alice", post("/api/v1/usage/sources/gw/pull")),
                Arguments.of("alice", get("/api/v1/usage/sources")),
                Arguments.of("alice", post("/api/v1/usage/sources/gw/retire").content("{\"stoppedAt\":\"2026-01-01T00:00:00Z\",\"reason\":\"r\"}")),
                // viewer: reads its own tenant and changes nothing, not even there.
                Arguments.of("victor", post("/api/v1/tenants").content("{\"id\":\"t-y\",\"displayName\":\"y\"}")),
                Arguments.of("victor", post("/api/v1/tenants/team-a/keys")),
                Arguments.of("victor", post(someKey)),
                Arguments.of("victor", get("/api/v1/tenants/team-b/keys")),
                Arguments.of("victor", get("/api/v1/tenants/team-b/usage")),
                Arguments.of("victor", get("/api/v1/audit")),
                Arguments.of("victor", get("/api/v1/audit/recent")),
                Arguments.of("victor", get("/api/v1/tenants/team-b/audit")),
                Arguments.of("victor", get("/api/v1/tenants/team-b/deployments")),
                Arguments.of("victor", get("/api/v1/tenants/team-b/training-jobs")),
                Arguments.of("victor", get("/api/v1/tenants/team-b/queues")),
                Arguments.of("victor", get("/api/v1/tenants/team-b/quota")),
                Arguments.of("victor", post("/api/v1/key-snapshot/publish")),
                Arguments.of("victor", get("/api/v1/usage/reconciliation").param("source", "gw")),
                // A tenant-admin of another tenant cannot reach team-a's keys through team-a's path.
                Arguments.of("bob", post("/api/v1/tenants/team-a/keys")),
                Arguments.of("bob", post(someKey)),
                // usage-reader (billing): every write is refused, and so is every read that is not usage.
                Arguments.of("billing", post("/api/v1/tenants").content("{\"id\":\"t-z\",\"displayName\":\"z\"}")),
                Arguments.of("billing", post("/api/v1/tenants/team-a/keys")),
                Arguments.of("billing", post(someKey)),
                Arguments.of("billing", post("/api/v1/key-snapshot/publish")),
                Arguments.of("billing", post("/api/v1/usage/sources/gw/pull")),
                Arguments.of("billing", post("/api/v1/usage/sources/gw/retire").content("{\"stoppedAt\":\"2026-01-01T00:00:00Z\",\"reason\":\"r\"}")),
                Arguments.of("billing", get("/api/v1/tenants/team-a/keys")),
                Arguments.of("billing", get("/api/v1/tenants/team-a")),
                Arguments.of("billing", get("/api/v1/audit")),
                Arguments.of("billing", get("/api/v1/audit/recent")),
                Arguments.of("billing", get("/api/v1/tenants/team-a/audit")),
                Arguments.of("billing", get("/api/v1/tenants/team-a/deployments")),
                Arguments.of("billing", get("/api/v1/tenants/team-a/training-jobs")),
                Arguments.of("billing", get("/api/v1/tenants/team-a/queues")),
                Arguments.of("billing", get("/api/v1/tenants/team-a/quota")),
                Arguments.of("billing", get("/api/v1/key-snapshot")),
                Arguments.of("billing", get("/api/v1/usage/reconciliation").param("source", "gw")));
    }

    @ParameterizedTest(name = "{0} {1}")
    @MethodSource("refused")
    void refusedWithoutSideEffects(String user, MockHttpServletRequestBuilder req) throws Exception {
        long keys = count("api_keys");
        long audit = count("audit_log");
        long tenantRows = count("tenants");
        mvc.perform(req.with(httpBasic(user, user + "-pw")).contentType(MediaType.APPLICATION_JSON))
                .andExpect(status().isForbidden());
        assertThat(count("api_keys")).isEqualTo(keys);
        assertThat(count("audit_log")).isEqualTo(audit);
        assertThat(count("tenants")).isEqualTo(tenantRows);
    }

    /** Mutation that turns this red: let a viewer chat, or an administrator, who has no tenant to charge. */
    @ParameterizedTest
    @CsvSource({"alice, true", "victor, false", "root, false", "billing, false"})
    void onlyWhoMayIssueATenantsKeysMayChatAsIt(String user, boolean chat) throws Exception {
        mvc.perform(get("/api/v1/me").with(httpBasic(user, user + "-pw")))
                .andExpect(status().isOk())
                .andExpect(jsonPath("$.chat").value(chat));
    }

    @Test
    void anonymousAndWrongPasswordAreUnauthenticated() throws Exception {
        mvc.perform(get("/api/v1/tenants")).andExpect(status().isUnauthorized());
        mvc.perform(get("/api/v1/tenants").with(httpBasic("alice", "wrong"))).andExpect(status().isUnauthorized());
        mvc.perform(get("/api/v1/tenants").with(httpBasic("nobody", "x"))).andExpect(status().isUnauthorized());
    }

    /**
     * No Basic challenge, so a browser never caches a credential that a forged cross-site POST could ride on.
     * Mutation that turns this red: restore httpBasic's default entry point.
     */
    @Test
    void aRefusalCarriesNoBasicChallenge() throws Exception {
        mvc.perform(post("/api/v1/key-snapshot/publish"))
                .andExpect(status().isUnauthorized())
                .andExpect(header().doesNotExist("WWW-Authenticate"));
        mvc.perform(post("/api/v1/key-snapshot/publish").with(httpBasic("root", "wrong")))
                .andExpect(status().isUnauthorized())
                .andExpect(header().doesNotExist("WWW-Authenticate"));
    }

    @Test
    void aPageSizeTheGatewayRefusesIsRefusedAtStartup() {
        org.assertj.core.api.Assertions.assertThatThrownBy(() -> new io.github.lkhun9311.gpuaas.controlapi.config
                        .ControlApiProperties.Usage(java.util.List.of(), java.util.List.of(), java.time.Duration.ofSeconds(1), 5001))
                .hasMessageContaining("at most 5000");
    }

    /** A key id from another tenant is as absent as one that never existed, and the key stays active. */
    @Test
    void anotherTenantsKeyCannotBeRevokedThroughOwnPath() throws Exception {
        JsonNode issued = issue("alice", "team-a");
        String id = issued.at("/key/id").asText();
        mvc.perform(post("/api/v1/tenants/team-b/keys/" + id + "/revoke").with(httpBasic("bob", "bob-pw")))
                .andExpect(status().isNotFound());
        assertThat(jdbc.sql("SELECT status FROM api_keys WHERE id = CAST(? AS uuid)").param(id)
                .query(String.class).single()).isEqualTo("active");
    }

    @Test
    void eachRoleCanDoWhatItShould() throws Exception {
        // Every test class shares one log, and a page of it holds 1000 entries, so only what this test adds is read.
        long before = jdbc.sql("SELECT COALESCE(MAX(id), 0) FROM audit_log").query(Long.class).single();
        JsonNode issued = issue("alice", "team-a");
        assertThat(issued.at("/secret").asText()).startsWith("gpk_");
        String id = issued.at("/key/id").asText();

        String listing = mvc.perform(get("/api/v1/tenants/team-a/keys").with(httpBasic("victor", "victor-pw")))
                .andExpect(status().isOk())
                .andReturn().getResponse().getContentAsString();
        assertThat(listing).contains(id).doesNotContain(issued.at("/secret").asText()).doesNotContain("key_hash");

        String visible = mvc.perform(get("/api/v1/tenants").with(httpBasic("victor", "victor-pw")))
                .andExpect(status().isOk())
                .andReturn().getResponse().getContentAsString();
        assertThat(visible).contains("team-a").doesNotContain("team-b");

        mvc.perform(get("/api/v1/tenants/team-a/usage").with(httpBasic("victor", "victor-pw")))
                .andExpect(status().isOk());
        mvc.perform(post("/api/v1/tenants/team-a/keys/" + id + "/revoke").with(httpBasic("alice", "alice-pw")))
                .andExpect(status().isOk());
        String audit = mvc.perform(get("/api/v1/audit").param("tenant", "team-a").param("limit", "1000")
                        .param("after", Long.toString(before))
                        .with(httpBasic("root", "root-pw")))
                .andExpect(status().isOk())
                .andReturn().getResponse().getContentAsString();
        assertThat(audit).contains("key.issue").contains("key.revoke").contains(id);
        mvc.perform(post("/api/v1/tenants").with(httpBasic("root", "root-pw")).contentType(MediaType.APPLICATION_JSON)
                        .content("{\"id\":\"team-c\",\"displayName\":\"C\"}"))
                .andExpect(status().isCreated());
    }

    /**
     * The usage-reader reads every tenant's usage, and its tenant listing is empty, because it is bound to none.
     *
     * <p>Mutation that turns this red: let canReadUsage answer only what canRead answers.
     */
    @Test
    void theUsageReaderReadsEveryTenantsUsageAndListsNoTenant() throws Exception {
        for (String t : new String[] {"team-a", "team-b"}) {
            mvc.perform(get("/api/v1/tenants/" + t + "/usage").with(httpBasic("billing", "billing-pw")))
                    .andExpect(status().isOk());
        }
        String visible = mvc.perform(get("/api/v1/tenants").with(httpBasic("billing", "billing-pw")))
                .andExpect(status().isOk())
                .andReturn().getResponse().getContentAsString();
        assertThat(json.readTree(visible).size()).isZero();
    }

    private JsonNode issue(String user, String tenant) throws Exception {
        String body = mvc.perform(post("/api/v1/tenants/" + tenant + "/keys").with(httpBasic(user, user + "-pw")))
                .andExpect(status().isCreated())
                .andReturn().getResponse().getContentAsString();
        return json.readTree(body);
    }

    private long count(String table) {
        return jdbc.sql("SELECT COUNT(*) FROM " + table).query(Long.class).single();
    }
}
