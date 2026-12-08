package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import io.fabric8.kubernetes.api.model.SecretBuilder;
import io.fabric8.kubernetes.client.server.mock.KubernetesCrudDispatcher;
import io.fabric8.kubernetes.client.server.mock.KubernetesMockServer;
import io.fabric8.mockwebserver.Context;
import io.fabric8.mockwebserver.MockWebServer;
import io.fabric8.mockwebserver.http.RecordedRequest;
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import io.opentelemetry.api.trace.SpanKind;
import io.opentelemetry.sdk.testing.exporter.InMemorySpanExporter;
import io.opentelemetry.sdk.trace.SdkTracerProvider;
import io.opentelemetry.sdk.trace.data.SpanData;
import java.nio.file.Files;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.HexFormat;
import java.util.List;
import java.util.concurrent.ThreadLocalRandom;
import java.util.concurrent.TimeUnit;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.env.YamlPropertySourceLoader;
import org.springframework.boot.test.autoconfigure.actuate.observability.AutoConfigureObservability;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.core.env.PropertySource;
import org.springframework.core.io.ClassPathResource;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * With tracing on, a caller's traceparent is the parent of the request's span, the database work is traced under it,
 * and both outbound calls carry the trace on: the gateway's usage endpoints and the apiserver's Secret write.
 *
 * <p>Mutations that turn this red: drop the sender context in {@code GatewayUsageClient.get}, or the interceptor in
 * {@code KeySnapshotConfig.kubernetesClient}.
 */
@AutoConfigureMockMvc
@AutoConfigureObservability(metrics = false)
class TracingTest extends PostgresTest {

    static final Caller ROOT = new Caller("root", null, Role.ADMIN, null);
    static final String NS = "gw";
    static final String SECRET = "gateway-api-keys";
    static final FakeGateway GW = new FakeGateway();
    static final ControlApiProperties.Source SRC;
    static final KubernetesMockServer APISERVER =
            new KubernetesMockServer(new Context(), new MockWebServer(), new HashMap<>(), new KubernetesCrudDispatcher(), false);

    static {
        try {
            SRC = GW.source("trace-gw", Files.createTempDirectory("trace"));
        } catch (java.io.IOException e) {
            throw new java.io.UncheckedIOException(e);
        }
        APISERVER.init();
        APISERVER.createClient().secrets().inNamespace(NS).resource(new SecretBuilder()
                .withNewMetadata().withName(SECRET).withNamespace(NS).endMetadata().build()).create();
        // The production client bean reads these when it is built, so the bean under test is the real one, pointed here.
        System.setProperty("kubernetes.master", APISERVER.url("/"));
        System.setProperty("kubernetes.auth.tryKubeConfig", "false");
        System.setProperty("kubernetes.auth.tryServiceAccount", "false");
    }

    @DynamicPropertySource
    static void props(DynamicPropertyRegistry r) {
        r.add("management.tracing.enabled", () -> "true");
        r.add("control-api.key-snapshot.enabled", () -> "true");
        r.add("control-api.key-snapshot.namespace", () -> NS);
        r.add("control-api.key-snapshot.secret-name", () -> SECRET);
        r.add("control-api.usage.sources[0].name", SRC::name);
        r.add("control-api.usage.sources[0].url", SRC::url);
        r.add("control-api.usage.sources[0].token-file", SRC::tokenFile);
    }

    @AfterAll
    static void stop() {
        GW.close();
        APISERVER.destroy();
        System.clearProperty("kubernetes.master");
        System.clearProperty("kubernetes.auth.tryKubeConfig");
        System.clearProperty("kubernetes.auth.tryServiceAccount");
    }

    @TestConfiguration
    static class Exporter {
        @Bean
        InMemorySpanExporter inMemorySpanExporter() {
            return InMemorySpanExporter.create();
        }
    }

    @Autowired MockMvc mvc;
    @Autowired InMemorySpanExporter spans;
    @Autowired SdkTracerProvider tracerProvider;
    @Autowired TenantService tenants;
    @Autowired TransactionTemplate tx;

    @BeforeEach
    void tenant() {
        if (tenants.find("team-a").isEmpty()) {
            tx.executeWithoutResult(s -> tenants.create(ROOT, "team-a", "team-a"));
        }
    }

    @Test
    void aKeyRequestIsTracedUnderTheCallerAndIntoTheApiserver() throws Exception {
        String traceId = hex(16);
        String parent = hex(8);
        drainApiserver();
        mvc.perform(post("/api/v1/tenants/team-a/keys").with(httpBasic("alice", "alice-pw"))
                        .header("traceparent", "00-" + traceId + "-" + parent + "-01"))
                .andExpect(status().isCreated());

        List<SpanData> trace = trace(traceId);
        assertThat(trace).filteredOn(s -> s.getKind() == SpanKind.SERVER)
                .singleElement()
                .satisfies(s -> assertThat(s.getParentSpanId()).isEqualTo(parent));
        assertThat(trace).extracting(SpanData::getName).contains("query", "publish key snapshot");

        List<RecordedRequest> writes = drainApiserver();
        assertThat(writes).isNotEmpty();
        assertThat(writes).allSatisfy(r -> assertThat(r.getHeader("traceparent")).contains(traceId));
    }

    @Test
    void aReconciliationCarriesTheTraceToTheGateway() throws Exception {
        String traceId = hex(16);
        GW.traceparents.clear();
        OffsetDateTime t = OffsetDateTime.of(2026, 12, 7, 0, 0, 0, 0, ZoneOffset.UTC);
        mvc.perform(get("/api/v1/usage/reconciliation").with(httpBasic("root", "root-pw"))
                        .param("source", SRC.name()).param("from", t.toString()).param("to", t.plusHours(1).toString())
                        .header("traceparent", "00-" + traceId + "-" + hex(8) + "-01"))
                .andExpect(status().isOk());

        List<SpanData> trace = trace(traceId);
        List<String> seen = new ArrayList<>();
        for (String[] got : GW.traceparents) {
            assertThat(got[1]).as("traceparent on %s", got[0]).isNotNull().startsWith("00-" + traceId + "-");
            String spanId = got[1].split("-")[2];
            // The gateway's parent is the client span of that very read, so the gateway's own span nests under it.
            assertThat(trace).filteredOn(s -> s.getSpanId().equals(spanId))
                    .singleElement()
                    .satisfies(s -> {
                        assertThat(s.getKind()).isEqualTo(SpanKind.CLIENT);
                        assertThat(s.getName()).isEqualTo("GET " + got[0]);
                    });
            seen.add(got[0]);
        }
        assertThat(seen).contains("/usage/records", "/usage");
    }

    /** The switch ships off, so a deployment that sets nothing exports nothing. */
    @Test
    void tracingShipsOff() throws Exception {
        List<PropertySource<?>> yaml =
                new YamlPropertySourceLoader().load("app", new ClassPathResource("application.yaml"));
        assertThat(yaml.get(0).getProperty("management.tracing.enabled")).isEqualTo(false);
        assertThat(yaml.get(0).getProperty("management.otlp.tracing.endpoint")).isNull();
    }

    private List<SpanData> trace(String traceId) {
        tracerProvider.forceFlush().join(10, TimeUnit.SECONDS);
        return spans.getFinishedSpanItems().stream().filter(s -> s.getTraceId().equals(traceId)).toList();
    }

    private static List<RecordedRequest> drainApiserver() throws InterruptedException {
        List<RecordedRequest> out = new ArrayList<>();
        RecordedRequest r;
        while ((r = APISERVER.takeRequest(200, TimeUnit.MILLISECONDS)) != null) {
            out.add(r);
        }
        return out;
    }

    private static String hex(int bytes) {
        byte[] b = new byte[bytes];
        ThreadLocalRandom.current().nextBytes(b);
        return HexFormat.of().formatHex(b);
    }
}
