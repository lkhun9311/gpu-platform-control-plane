package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import static org.assertj.core.api.Assertions.assertThat;
import static org.hamcrest.Matchers.contains;
import static org.hamcrest.Matchers.containsString;
import static org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore;
import java.util.List;
import java.util.UUID;
import java.util.function.Supplier;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Import;
import org.springframework.context.annotation.Primary;
import org.springframework.http.MediaType;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.ResultActions;
import org.springframework.test.web.servlet.request.MockHttpServletRequestBuilder;

/**
 * Node maintenance over REST: who may ask, what a wrong request is answered and what an answer says.
 *
 * <p>Mutation that turns this red: take the PreAuthorize off NodeMaintenanceController.
 */
@AutoConfigureMockMvc
@Import(NodeMaintenanceApiTest.Cluster.class)
// The loop is on and its first pass is after the test, so the test makes each pass itself.
@TestPropertySource(properties = {
    "control-api.node-maintenance.enabled=true", "control-api.node-maintenance.interval=1h", "control-api.node-maintenance.settle=4h"
})
class NodeMaintenanceApiTest extends PostgresTest {

    @TestConfiguration
    static class Cluster {
        @Bean
        @Primary
        FakeNodes fakeNodes() {
            return new FakeNodes();
        }
    }

    @Autowired MockMvc mvc;
    @Autowired FakeNodes cluster;
    @Autowired MaintenanceStore store;
    @Autowired MaintenanceProperties props;
    @Autowired JdbcClient jdbc;
    @Autowired ObjectMapper json;

    @BeforeEach
    void start() {
        jdbc.sql("UPDATE node_maintenances SET phase = 'ABANDONED', checks_since = NULL WHERE phase NOT IN ('RETURNED', 'CANCELLED', 'ABANDONED')").update();
        cluster.nodes.clear();
        cluster.add("gpu-1", 4);
    }

    private ResultActions ask(String user, MockHttpServletRequestBuilder req) throws Exception {
        return mvc.perform(req.with(httpBasic(user, user + "-pw")).contentType(MediaType.APPLICATION_JSON));
    }

    private static MockHttpServletRequestBuilder request(String key, String body) {
        return post("/api/v1/node-maintenances").header("Idempotency-Key", key).content(body);
    }

    private static final String BODY = "{\"node\":\"gpu-1\",\"reason\":\"driver update\"}";

    @Test
    void r16OnlyAnAdministratorMayAsk() throws Exception {
        String one = "/api/v1/node-maintenances/" + UUID.randomUUID();
        List<Supplier<MockHttpServletRequestBuilder>> all = List.of(() -> get("/api/v1/nodes"), () -> get("/api/v1/node-maintenances"),
                () -> request("k", BODY), () -> get(one), () -> post(one + "/complete"), () -> post(one + "/cancel"));
        for (String user : List.of("alice", "victor", "bob", "billing")) {
            for (var r : all) {
                ask(user, r.get()).andExpect(status().isForbidden());
            }
        }
        for (var r : all) {
            mvc.perform(r.get().contentType(MediaType.APPLICATION_JSON)).andExpect(status().isUnauthorized());
        }
        assertThat(store.open()).isEmpty();
    }

    @Test
    void aMaintenanceIsAskedForReadAndCancelled() throws Exception {
        String key = UUID.randomUUID().toString();
        String id = json.readTree(ask("root", request(key, BODY)).andExpect(status().isAccepted())
                .andExpect(jsonPath("$.phase").value("REQUESTED")).andExpect(jsonPath("$.expectedGpus").value(4))
                .andExpect(jsonPath("$.requestedBy").value("root"))
                .andReturn().getResponse().getContentAsString()).get("id").asText();
        ask("root", request(key, BODY)).andExpect(status().isAccepted()).andExpect(jsonPath("$.id").value(id));
        ask("root", request("another", BODY)).andExpect(status().isConflict()).andExpect(jsonPath("$.detail").value(containsString(id)));

        new MaintenanceReconciler(cluster, store, props).reconcile();
        ask("root", get("/api/v1/nodes")).andExpect(status().isOk()).andExpect(jsonPath("$[0].name").value("gpu-1"))
                .andExpect(jsonPath("$[0].maintenanceTaint").value(id)).andExpect(jsonPath("$[0].maintenance.phase").value("DRAINING"));
        ask("root", get("/api/v1/node-maintenances/" + id)).andExpect(status().isOk())
                .andExpect(jsonPath("$.steps[*].phase").value(contains("REQUESTED", "BLOCKING", "DRAINING")));
        ask("root", post("/api/v1/node-maintenances/" + id + "/complete")).andExpect(status().isConflict());
        ask("root", post("/api/v1/node-maintenances/" + id + "/cancel")).andExpect(status().isAccepted())
                .andExpect(jsonPath("$.phase").value("CANCELLING"));
        ask("root", get("/api/v1/node-maintenances")).andExpect(status().isOk()).andExpect(jsonPath("$[0].id").value(id));
    }

    @Test
    void aWrongRequestIsRefusedByWhatIsWrong() throws Exception {
        ask("root", post("/api/v1/node-maintenances").content(BODY)).andExpect(status().isBadRequest());
        ask("root", request(" ", BODY)).andExpect(status().isBadRequest());
        ask("root", request("k".repeat(201), BODY)).andExpect(status().isBadRequest());
        ask("root", request("k", "{\"node\":\"gpu-1\",\"reason\":\"\"}")).andExpect(status().isBadRequest());
        ask("root", request("k", "{\"node\":\"gpu-1\",\"reason\":\"r\",\"expectedGpus\":0}")).andExpect(status().isBadRequest());
        ask("root", request("k", "{\"node\":\"no-such\",\"reason\":\"r\"}")).andExpect(status().isNotFound());
        ask("root", get("/api/v1/node-maintenances/" + UUID.randomUUID())).andExpect(status().isNotFound());
        ask("root", get("/api/v1/node-maintenances/not-an-id")).andExpect(status().isBadRequest());
    }
}
