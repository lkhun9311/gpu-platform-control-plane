package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import org.hamcrest.Matchers;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.http.MediaType;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * A malformed key request is the caller's mistake, so it is a 400 that leaves no key and no audit entry behind.
 *
 * <p>Mutation that turns this red: drop the null-element check in {@code ApiKeyService.issue}, which lets the
 * {@code TreeSet} copy throw a NullPointerException that answers 500.
 */
@AutoConfigureMockMvc
class IssueKeyBodyTest extends PostgresTest {

    static final Caller ROOT = new Caller("root", null, Role.ADMIN, null);

    @Autowired MockMvc mvc;
    @Autowired TenantService tenants;
    @Autowired JdbcClient jdbc;
    @Autowired TransactionTemplate tx;

    @BeforeEach
    void tenant() {
        if (tenants.find("team-a").isEmpty()) {
            tx.executeWithoutResult(s -> tenants.create(ROOT, "team-a", "team-a"));
        }
    }

    @ParameterizedTest
    @ValueSource(strings = {
        "{\"scopes\":[null]}",
        "{\"scopes\":[\"inference\",null]}",
        "{\"scopes\":[null,\"inference\"]}",
        // The rest already answered 400 before the fix; they stay here so a later change to the body cannot regress them.
        "{\"scopes\":[\"\"]}",
        "{\"scopes\":[\"admin\"]}",
        "{\"scopes\":\"inference\"}",
        "{\"scopes\":[[\"inference\"]]}",
        "{\"scopes\":[{}]}",
    })
    void aMalformedScopeListIsRefusedWithoutSideEffects(String body) throws Exception {
        long keys = count("api_keys");
        long audit = count("audit_log");
        mvc.perform(post("/api/v1/tenants/team-a/keys").with(httpBasic("alice", "alice-pw"))
                        .contentType(MediaType.APPLICATION_JSON).content(body))
                .andExpect(status().isBadRequest())
                .andExpect(jsonPath("$.status").value(400))
                .andExpect(jsonPath("$.detail", Matchers.not(Matchers.emptyOrNullString())));
        assertThat(count("api_keys")).isEqualTo(keys);
        assertThat(count("audit_log")).isEqualTo(audit);
    }

    private long count(String table) {
        return jdbc.sql("SELECT COUNT(*) FROM " + table).query(Long.class).single();
    }
}
