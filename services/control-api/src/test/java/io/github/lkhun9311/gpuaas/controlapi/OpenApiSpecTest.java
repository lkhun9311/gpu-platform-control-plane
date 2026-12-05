package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.SerializationFeature;
import java.nio.file.Files;
import java.nio.file.Path;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.test.web.servlet.MockMvc;

/**
 * The committed openapi.json is the spec the running service serves.
 * Run with -DupdateOpenApi=true to rewrite it after an intended API change.
 */
@AutoConfigureMockMvc
class OpenApiSpecTest extends PostgresTest {

    static final Path SPEC = Path.of("openapi.json");

    @Autowired MockMvc mvc;

    @Test
    void committedSpecMatchesTheServedOne() throws Exception {
        String body = mvc.perform(get("/v3/api-docs")).andExpect(status().isOk())
                .andReturn().getResponse().getContentAsString();
        ObjectMapper m = new ObjectMapper().enable(SerializationFeature.INDENT_OUTPUT)
                .enable(SerializationFeature.ORDER_MAP_ENTRIES_BY_KEYS);
        JsonNode served = m.readTree(body);
        // The server URL is the test's own random address, which is not part of the contract.
        ((com.fasterxml.jackson.databind.node.ObjectNode) served).remove("servers");
        String pretty = m.writeValueAsString(m.treeToValue(served, Object.class)) + "\n";
        if (Boolean.getBoolean("updateOpenApi")) {
            Files.writeString(SPEC, pretty);
        }
        assertThat(Files.exists(SPEC)).as("openapi.json is missing; run with -DupdateOpenApi=true").isTrue();
        assertThat(Files.readString(SPEC)).isEqualTo(pretty);
    }
}
