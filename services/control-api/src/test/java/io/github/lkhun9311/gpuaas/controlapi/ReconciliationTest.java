package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageLedger;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.util.List;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.web.servlet.MockMvc;

/** The reconciliation endpoint against a gateway: matched when the copy is whole, and a gap named when it is not. */
@AutoConfigureMockMvc
class ReconciliationTest extends PostgresTest {

    static final OffsetDateTime T0 = OffsetDateTime.of(2026, 12, 3, 8, 0, 0, 0, ZoneOffset.UTC);
    static final FakeGateway GW = new FakeGateway();
    static final ControlApiProperties.Source SRC;

    static {
        try {
            SRC = GW.source("recon-gw", Files.createTempDirectory("recon"));
        } catch (java.io.IOException e) {
            throw new java.io.UncheckedIOException(e);
        }
    }

    @DynamicPropertySource
    static void source(DynamicPropertyRegistry r) {
        r.add("control-api.usage.sources[0].name", SRC::name);
        r.add("control-api.usage.sources[0].url", SRC::url);
        r.add("control-api.usage.sources[0].token-file", SRC::tokenFile);
    }

    @AfterAll
    static void stop() {
        GW.close();
    }

    @Autowired MockMvc mvc;
    @Autowired ObjectMapper json;
    @Autowired UsageLedger ledger;

    @Test
    void reconcilesAfterPullingAndNamesAGap() throws Exception {
        for (int i = 0; i < 120; i++) {
            GW.add(i % 2 == 0 ? "recon-a" : "recon-b", 4, 9, T0.plusSeconds(i));
        }
        JsonNode r = reconcile();
        assertThat(r.at("/matched").asBoolean()).isTrue();
        assertThat(r.at("/tenants").size()).isEqualTo(2);
        assertThat(r.at("/tenants/0/ledgerOutputTokens").asLong()).isEqualTo(60 * 9);

        // A row only this side holds, as a gateway that pruned it or a stray copy would leave: the gap is named.
        ledger.append(SRC.name(), "stray", List.of(UsageLedgerTest.row(999, "recon-a", 1, 1, T0.plusSeconds(5))));
        JsonNode gap = reconcile();
        assertThat(gap.at("/matched").asBoolean()).isFalse();
        assertThat(gap.at("/tenants/0/tenant").asText()).isEqualTo("recon-a");
        assertThat(gap.at("/tenants/0/ledgerRequests").asLong() - gap.at("/tenants/0/gatewayRequests").asLong())
                .isEqualTo(1);
    }

    private JsonNode reconcile() throws Exception {
        String body = mvc.perform(get("/api/v1/usage/reconciliation")
                        .param("source", SRC.name())
                        .param("from", T0.minusMinutes(1).toString())
                        .param("to", T0.plusHours(1).toString())
                        .with(httpBasic("root", "root-pw")))
                .andExpect(status().isOk())
                .andReturn().getResponse().getContentAsString();
        return json.readTree(body);
    }
}
