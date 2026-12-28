package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.key.ApiKeyService;
import io.github.lkhun9311.gpuaas.controlapi.key.KeyLimitException;
import io.github.lkhun9311.gpuaas.controlapi.key.KeyLimits;
import io.github.lkhun9311.gpuaas.controlapi.key.port.ActiveKeys;
import io.github.lkhun9311.gpuaas.controlapi.key.port.ApiKeyByHash;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.security.TestAccess;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import java.util.List;
import java.util.UUID;
import org.hamcrest.Matchers;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.http.MediaType;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * The active keys are bounded, because all of them are entries of the one size-limited Secret the gateway reads.
 *
 * <p>Mutation that turns the first two red: drop the call to {@code refuseAboveLimits} in {@code ApiKeyService.issue}.
 * Mutation that turns the third red: count revoked keys too.
 */
@AutoConfigureMockMvc
@TestPropertySource(properties = "control-api.keys.max-active-per-tenant=2")
class KeyLimitTest extends PostgresTest {

    static final Caller ROOT = new Caller("root", null, Role.ADMIN, null);

    @Autowired MockMvc mvc;
    @Autowired ApiKeyService keys;
    @Autowired TenantService tenants;
    @Autowired AuditLog audit;
    @Autowired ApiKeyByHash byHash;
    @Autowired ActiveKeys activeKeys;
    @Autowired JdbcClient jdbc;
    @Autowired TransactionTemplate tx;

    @Test
    void anIssuePastTheTenantBoundIsA409ThatLeavesNothingBehind() throws Exception {
        String tenant = tenant();
        keys.issue(ROOT, tenant, List.of("inference"));
        keys.issue(ROOT, tenant, List.of("inference"));
        long version = version();
        long audits = count("audit_log");

        mvc.perform(post("/api/v1/tenants/" + tenant + "/keys").with(httpBasic("root", "root-pw"))
                        .contentType(MediaType.APPLICATION_JSON).content("{}"))
                .andExpect(status().isConflict())
                .andExpect(jsonPath("$.detail", Matchers.containsString("control-api.keys.max-active-per-tenant")));

        assertThat(active(tenant)).isEqualTo(2);
        assertThat(version()).isEqualTo(version);
        assertThat(count("audit_log")).isEqualTo(audits);
    }

    @Test
    void anIssuePastTheTotalBoundIsRefusedForEveryTenant() {
        String tenant = tenant();
        long total = jdbc.sql("SELECT count(*) FROM api_keys WHERE status = 'active'").query(Long.class).single();
        // Built by hand because the total depends on what earlier test classes left in the shared database.
        ApiKeyService bounded =
                new ApiKeyService(jdbc, tenants, audit, byHash, activeKeys, new KeyLimits(1000, (int) total + 1),
                        TestAccess.byRole());
        tx.executeWithoutResult(s -> bounded.issue(ROOT, tenant, List.of("inference")));

        assertThatThrownBy(() -> tx.executeWithoutResult(s -> bounded.issue(ROOT, tenant(), List.of("inference"))))
                .isInstanceOf(KeyLimitException.class)
                .hasMessageContaining("control-api.keys.max-active");

        // Mutation that turns this red: give every caller the message with the total.
        Caller theirs = new Caller("own", null, Role.TENANT_ADMIN, tenant);
        assertThatThrownBy(() -> tx.executeWithoutResult(s -> bounded.issue(theirs, tenant, List.of("inference"))))
                .isInstanceOf(KeyLimitException.class)
                .hasMessage("the platform can hold no more active keys now; revoke one or ask an administrator");
    }

    @Test
    void aRevokedKeyMakesRoomAgain() {
        String tenant = tenant();
        ApiKeyService.IssuedKey first = keys.issue(ROOT, tenant, List.of("inference"));
        keys.issue(ROOT, tenant, List.of("inference"));
        assertThatThrownBy(() -> keys.issue(ROOT, tenant, List.of("inference"))).isInstanceOf(KeyLimitException.class);

        keys.revoke(ROOT, tenant, first.key().id());

        keys.issue(ROOT, tenant, List.of("inference"));
        assertThat(active(tenant)).isEqualTo(2);
    }

    // Mutation that turns this red: drop the ceiling from KeyLimits.
    @Test
    void aTotalTheSecretCannotHoldIsRefused() {
        assertThat(new KeyLimits(1000, 7825).maxActive()).isEqualTo(7825);
        assertThatThrownBy(() -> new KeyLimits(1000, 7826))
                .isInstanceOf(IllegalArgumentException.class)
                .hasMessageContaining("at most 7825");
    }

    private String tenant() {
        String id = "key-limit-" + UUID.randomUUID().toString().substring(0, 8);
        tx.executeWithoutResult(s -> tenants.create(ROOT, id, id));
        return id;
    }

    private long active(String tenant) {
        return jdbc.sql("SELECT count(*) FROM api_keys WHERE status = 'active' AND tenant_id = ?")
                .param(tenant).query(Long.class).single();
    }

    private long version() {
        return jdbc.sql("SELECT version FROM key_snapshot_state WHERE id = 1").query(Long.class).single();
    }

    private long count(String table) {
        return jdbc.sql("SELECT count(*) FROM " + table).query(Long.class).single();
    }
}
