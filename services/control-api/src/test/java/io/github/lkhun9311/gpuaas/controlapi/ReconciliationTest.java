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
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;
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

    /**
     * Each of the three compared quantities differing alone is a mismatch.
     * The gap above differs in all three at once, so a comparison that dropped one of them still named it.
     */
    @ParameterizedTest
    @CsvSource({"requests, 1, 0, 0", "input, 0, 1, 0", "output, 0, 0, 1"})
    void aDifferenceInOneQuantityAloneIsAMismatch(String which, long requests, long input, long output)
            throws Exception {
        String tenant = "recon-one-" + which;
        // A window of its own, a day per case away from the other test's rows.
        OffsetDateTime from = T0.plusDays(1 + requests + 2 * input + 3 * output);
        for (int i = 0; i < 10; i++) {
            GW.add(tenant, 4, 9, from.plusSeconds(i));
        }
        assertThat(reconcile(from, from.plusHours(1)).at("/matched").asBoolean()).isTrue();

        GW.reportSkew.put(tenant, new long[] {requests, input, output});
        JsonNode r;
        try {
            r = reconcile(from, from.plusHours(1));
        } finally {
            GW.reportSkew.remove(tenant);
        }

        assertThat(r.at("/tenants").size()).isEqualTo(1);
        JsonNode t = r.at("/tenants/0");
        assertThat(t.at("/tenant").asText()).isEqualTo(tenant);
        assertThat(t.at("/gatewayRequests").asLong() - t.at("/ledgerRequests").asLong()).isEqualTo(requests);
        assertThat(t.at("/gatewayInputTokens").asLong() - t.at("/ledgerInputTokens").asLong()).isEqualTo(input);
        assertThat(t.at("/gatewayOutputTokens").asLong() - t.at("/ledgerOutputTokens").asLong()).isEqualTo(output);
        assertThat(t.at("/matched").asBoolean()).as("the tenant's row").isFalse();
        assertThat(r.at("/matched").asBoolean()).as("the whole report").isFalse();
    }

    private JsonNode reconcile() throws Exception {
        return reconcile(T0.minusMinutes(1), T0.plusHours(1));
    }

    private JsonNode reconcile(OffsetDateTime from, OffsetDateTime to) throws Exception {
        String body = mvc.perform(get("/api/v1/usage/reconciliation")
                        .param("source", SRC.name())
                        .param("from", from.toString())
                        .param("to", to.toString())
                        .with(httpBasic("root", "root-pw")))
                .andExpect(status().isOk())
                .andReturn().getResponse().getContentAsString();
        return json.readTree(body);
    }
}
