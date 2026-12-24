package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayLedger;
import java.nio.file.Files;
import java.nio.file.Path;
import org.junit.jupiter.api.Test;

/**
 * The gateway's usage export is read here through GatewayLedger.Page, which ignores unknown fields.
 * A field the gateway renamed would therefore read as null with no error, and FakeGateway would not notice,
 * because it serializes the same Page.
 * The gateway's own test pins its output to this golden, so reading the golden here ties the two sides together.
 */
class GatewayExportContractTest {

    // Gradle runs tests from services/control-api, and the golden lives beside the Go handler that writes it.
    static final Path GOLDEN = Path.of("../../internal/usage/testdata/export-page.json");

    @Test
    void readsEveryFieldTheGatewayExportWrites() throws Exception {
        ObjectMapper json = new ObjectMapper();
        JsonNode golden = json.readTree(Files.readAllBytes(GOLDEN));
        GatewayLedger.Page page = json.readValue(GOLDEN.toFile(), GatewayLedger.Page.class);
        // Writing the page back must give the golden again: a field the reader missed comes back null or absent.
        JsonNode back = json.readTree(json.writeValueAsBytes(page));
        assertThat(back).isEqualTo(golden);
        assertThat(page.records()).hasSize(2);
        assertThat(page.losses()).hasSize(1);
        assertThat(page.losses().get(0).records()).isEqualTo(3);
    }
}
