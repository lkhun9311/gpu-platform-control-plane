package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.header;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayLedger;
import io.github.lkhun9311.gpuaas.controlapi.usage.LoggedRequestId;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageLedger;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.OffsetDateTime;
import java.util.ArrayList;
import java.util.List;
import java.util.UUID;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.extension.ExtendWith;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.logging.LoggingSystem;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.boot.test.system.CapturedOutput;
import org.springframework.boot.test.system.OutputCaptureExtension;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.web.servlet.MockMvc;

/**
 * What the control API gives someone explaining one request: its ledger rows by request id, and log lines that carry
 * the identifiers under the gateway's names and nothing a caller must keep secret.
 *
 * <p>Mutation that turns the lines' tests red: remove the rename block from application.yaml, or RequestIdFilter.
 */
@AutoConfigureMockMvc
@ExtendWith(OutputCaptureExtension.class)
@TestPropertySource(properties = "logging.structured.format.console=logstash")
class RequestEvidenceTest extends PostgresTest {

    static final String TRACE = "0af7651916cd43dd8448eb211c80319c";

    @Autowired MockMvc mvc;
    @Autowired UsageLedger ledger;
    @Autowired IngestMarks marks;
    private final ObjectMapper json = new ObjectMapper();

    /** An earlier context of the same JVM already set the log format up, and the logging system does that only once. */
    @BeforeAll
    @AfterAll
    static void forgetTheLogFormat() {
        LoggingSystem.get(RequestEvidenceTest.class.getClassLoader()).cleanUp();
    }

    static GatewayLedger.Row row(String entry, String rid, long seq, long out) {
        return new GatewayLedger.Row(seq, entry, rid, "team-a", "m", 200, "cut_short", "upstream", "engine_partial", 5,
                out, 1, null, "", "2026-12-20T10:00:0" + seq + "Z", "2026-12-20T10:00:09Z", TRACE);
    }

    @Test
    void oneRequestIdAnswersEveryHandlingWithHowCompleteTheLedgerIs() throws Exception {
        String rid = "retry/" + UUID.randomUUID();
        String first = UUID.randomUUID().toString();
        String second = UUID.randomUUID().toString();
        ledger.append("gw-evidence", "L", List.of(row(first, rid, 1, 7), row(second, rid, 2, 9)));
        mvc.perform(get("/api/v1/usage/requests").param("requestId", rid).with(httpBasic("root", "root-pw")))
                .andExpect(status().isOk())
                .andExpect(jsonPath("$.entries.length()").value(2))
                .andExpect(jsonPath("$.entries[0].entryId").value(first))
                .andExpect(jsonPath("$.entries[1].outputTokens").value(9))
                .andExpect(jsonPath("$.entries[0].cutShort").value("upstream"))
                .andExpect(jsonPath("$.entries[0].traceId").value(TRACE))
                .andExpect(jsonPath("$.truncated").value(false))
                .andExpect(jsonPath("$.sources").isArray());
    }

    /**
     * A gateway taken out of the configuration can have left a gap, and only the ledger still knows of it.
     *
     * <p>Mutations that turn this red: list the configured sources only; leave out the sources that have only a gap, or
     * only a row.
     */
    @Test
    void everySourceTheLedgerEverReadAnswersForItsGaps() throws Exception {
        String rid = UUID.randomUUID().toString();
        String read = "gw-removed-" + rid;
        String gapOnly = "gw-gap-only-" + rid;
        String rowOnly = "gw-row-only-" + rid;
        OffsetDateTime from = OffsetDateTime.parse("2026-12-20T10:00:00Z");
        marks.claimSource(read, "L");
        marks.markCaughtUp(read, from);
        marks.recordGap(read, "loss:L:1", from, null, null, "killed");
        marks.recordGap(gapOnly, "loss:L:1", from, from.plusHours(1), null, "counted lost");
        ledger.append(rowOnly, "L", List.of(row(UUID.randomUUID().toString(), rid, 1, 7)));
        mvc.perform(get("/api/v1/usage/requests").param("requestId", rid).with(httpBasic("root", "root-pw")))
                .andExpect(status().isOk())
                .andExpect(jsonPath("$.sources[?(@.source=='" + read + "')].gaps[0].reason").value("killed"))
                .andExpect(jsonPath("$.sources[?(@.source=='" + read + "')].caughtUpAt").value("2026-12-20T10:00:00Z"))
                .andExpect(jsonPath("$.sources[?(@.source=='" + gapOnly + "')].gaps[0].reason").value("counted lost"))
                .andExpect(jsonPath("$.sources[?(@.source=='" + rowOnly + "')].caughtUpAt").value((Object) null));
    }

    /** Mutation that turns this red: apply the entry after the limit, or not at all. */
    @Test
    void oneEntryIsFoundHoweverManyShareItsRequestId() throws Exception {
        String rid = UUID.randomUUID().toString();
        List<GatewayLedger.Row> rows = new ArrayList<>();
        for (int i = 0; i <= 100; i++) {
            rows.add(row(UUID.randomUUID().toString(), rid, 1, 7));
        }
        String last = "zz-" + rid;
        rows.add(row(last, rid, 2, 9));
        ledger.append("gw-evidence", "L", rows);
        mvc.perform(get("/api/v1/usage/requests").param("requestId", rid).with(httpBasic("root", "root-pw")))
                .andExpect(jsonPath("$.entries.length()").value(100))
                .andExpect(jsonPath("$.truncated").value(true));
        mvc.perform(get("/api/v1/usage/requests").param("requestId", rid).param("entryId", last)
                .with(httpBasic("root", "root-pw")))
                .andExpect(jsonPath("$.entries.length()").value(1))
                .andExpect(jsonPath("$.entries[0].entryId").value(last))
                .andExpect(jsonPath("$.truncated").value(false));
    }

    /** The gateway already replaced an id that fits no row by its hash, and hashing that again would lose the request. */
    @Test
    void aRowKeptUnderTheGatewaysHashIsLoggedUnderTheSameHash(CapturedOutput out) throws Exception {
        String hash = "sha256:705d31db719ecb7cd6b2b61a9d916e02ef32836a6d4ccc6dfa31a5856c48b566";
        String entry = UUID.randomUUID().toString();
        ledger.append("gw-evidence", "L", List.of(row(entry, hash, 1, 7)));
        ledger.append("gw-evidence", "L", List.of(row(entry, hash, 1, 8)));
        assertThat(lineWith(out, entry).path("request_id").asText()).isEqualTo(hash);
    }

    /**
     * Two tenants can choose one request id, and each may see its own handling only.
     *
     * <p>Mutations that turn this red: leave the tenant out of the query; let any caller ask for any tenant.
     */
    @Test
    void aTenantsPeopleReadTheirOwnHandlingOfARequestIdAndNoOther() throws Exception {
        String rid = UUID.randomUUID().toString();
        String own = UUID.randomUUID().toString();
        GatewayLedger.Row theirs = new GatewayLedger.Row(2, UUID.randomUUID().toString(), rid, "team-b", "m", 200,
                "completed", "", "engine_final", 5, 9, 1, null, "", "2026-12-20T10:00:02Z", "2026-12-20T10:00:09Z", TRACE);
        ledger.append("gw-evidence", "L", List.of(row(own, rid, 1, 7), theirs));
        mvc.perform(get("/api/v1/tenants/team-a/usage/requests").param("requestId", rid).with(httpBasic("victor", "victor-pw")))
                .andExpect(status().isOk())
                .andExpect(jsonPath("$.entries.length()").value(1))
                .andExpect(jsonPath("$.entries[0].entryId").value(own));
        mvc.perform(get("/api/v1/tenants/team-b/usage/requests").param("requestId", rid).with(httpBasic("victor", "victor-pw")))
                .andExpect(status().isForbidden());
    }

    @Test
    void onlyAnAdministratorMayAskAcrossTenants() throws Exception {
        for (String user : List.of("alice", "billing")) {
            mvc.perform(get("/api/v1/usage/requests").param("requestId", "x").with(httpBasic(user, user + "-pw")))
                    .andExpect(status().isForbidden());
        }
    }

    @Test
    void aConflictingRowIsLoggedUnderTheRequestsIds(CapturedOutput out) throws Exception {
        String rid = UUID.randomUUID().toString();
        String entry = UUID.randomUUID().toString();
        ledger.append("gw-evidence", "L", List.of(row(entry, rid, 1, 7)));
        ledger.append("gw-evidence", "L", List.of(row(entry, rid, 1, 8)));
        JsonNode line = lineWith(out, rid);
        assertThat(line.path("trace_id").asText()).isEqualTo(TRACE);
        assertThat(line.path("tenant").asText()).isEqualTo("team-a");
        assertThat(line.path("entry_id").asText()).isEqualTo(entry);
        assertThat(line.path("msg").asText()).contains("disagrees");
        assertThat(line.path("ts").asText()).isNotEmpty();
    }

    @Test
    void aRefusedCallsLineHasItsRequestIdAndNotItsCredential(CapturedOutput out) throws Exception {
        String rid = UUID.randomUUID().toString();
        mvc.perform(get("/api/v1/usage/requests").param("requestId", "x").header("X-Request-Id", rid)
                .header("Authorization", "Bearer PLANTED-CREDENTIAL-3c1d")).andExpect(status().isUnauthorized());
        assertThat(lineWith(out, rid).path("request_id").asText()).isEqualTo(rid);
        assertThat(out.getAll()).doesNotContain("PLANTED-CREDENTIAL-3c1d");
    }

    /**
     * A call has not been authenticated when its id is logged, so only a short plain id is logged as it came.
     * The expected hash is the gateway's own for the same id, so one search finds both services' lines.
     *
     * <p>Mutation that turns this red: log the header as it came, or answer with the hash.
     */
    @Test
    void anIdThatIsNotPlainIsLoggedAsTheGatewaysHashAndAnsweredAsSent(CapturedOutput out) throws Exception {
        String rid = "PLANTED TEXT in an id";
        mvc.perform(get("/api/v1/usage/requests").param("requestId", "x").header("X-Request-Id", rid)
                .header("Authorization", "Bearer PLANTED-CREDENTIAL-3c1d")).andExpect(status().isUnauthorized())
                .andExpect(header().string("X-Request-Id", rid));
        String entry = UUID.randomUUID().toString();
        ledger.append("gw-evidence", "L", List.of(row(entry, rid, 1, 7)));
        ledger.append("gw-evidence", "L", List.of(row(entry, rid, 1, 8)));
        String hash = "sha256:705d31db719ecb7cd6b2b61a9d916e02ef32836a6d4ccc6dfa31a5856c48b566";
        assertThat(lineWith(out, "a REST request was refused").path("request_id").asText()).isEqualTo(hash);
        assertThat(lineWith(out, entry).path("request_id").asText()).isEqualTo(hash);
        assertThat(out.getAll()).doesNotContain("PLANTED TEXT");
    }

    /** The collector masks these, so a stored line could be found by their hash alone. */
    @Test
    void anIdTheCollectorMasksIsLoggedAsTheGatewaysHash() throws Exception {
        assertThat(LoggedRequestId.of("gpk_test", StandardCharsets.UTF_8))
                .isEqualTo("sha256:72aa4bb55bdd2a28ac83ae50b476d0fd7a514c02a7a40356445a2e703f86cbd3");
        assertThat(LoggedRequestId.of("eyJhbGci.eyJzdWIi.c2ln", StandardCharsets.UTF_8))
                .isEqualTo("sha256:666bc1a52749d0bb44337d13b40522f68b7b684a18b7ae6037f4a210615cbc4a");
        String config = Files.readString(Path.of("../../config/incident-logs/collector-config.yaml"));
        assertThat(config).contains("\"" + LoggedRequestId.MASKED_IN_LOGS.replace("\\", "\\\\") + "\", \"[masked]\"");
    }

    private JsonNode lineWith(CapturedOutput out, String text) throws Exception {
        for (String l : out.getAll().split("\n")) {
            if (l.startsWith("{") && l.contains(text)) {
                return json.readTree(l);
            }
        }
        throw new AssertionError("no JSON line holds " + text);
    }
}
