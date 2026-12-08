package io.github.lkhun9311.gpuaas.controlapi.usage;

import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.micrometer.observation.Observation;
import io.micrometer.observation.ObservationRegistry;
import io.micrometer.observation.transport.RequestReplySenderContext;
import java.io.IOException;
import java.io.UncheckedIOException;
import java.net.URI;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.time.OffsetDateTime;
import java.time.format.DateTimeFormatter;
import org.springframework.stereotype.Component;

/** Reads a gateway's ledger over its metrics port; it never writes to the gateway. */
@Component
public class GatewayUsageClient {

    private static final Duration TIMEOUT = Duration.ofSeconds(10);

    /** Not http.client.requests, whose tag set Spring's own clients own; one name with two tag sets breaks some registries. */
    static final String OBSERVATION = "control_api.gateway.read";

    private final HttpClient http = HttpClient.newBuilder().connectTimeout(TIMEOUT).build();
    private final ObjectMapper json;
    private final ObservationRegistry observations;

    public GatewayUsageClient(ObjectMapper json, ObservationRegistry observations) {
        this.json = json;
        this.observations = observations;
    }

    public GatewayLedger.Page page(ControlApiProperties.Source source, long after, int limit) {
        return get(source, "/usage/records?after=" + after + "&limit=" + limit, GatewayLedger.Page.class);
    }

    public GatewayLedger.Report report(ControlApiProperties.Source source, OffsetDateTime from, OffsetDateTime to) {
        DateTimeFormatter f = DateTimeFormatter.ISO_OFFSET_DATE_TIME;
        return get(source, "/usage?from=" + enc(f.format(from)) + "&to=" + enc(f.format(to)), GatewayLedger.Report.class);
    }

    private <T> T get(ControlApiProperties.Source source, String path, Class<T> type) {
        String route = path.substring(0, path.indexOf('?'));
        // The JDK client is not instrumented by Spring, so the read is observed here.
        // The sender context is what makes the tracing handler write traceparent into the request before it is built.
        RequestReplySenderContext<HttpRequest.Builder, HttpResponse<byte[]>> ctx =
                new RequestReplySenderContext<>((b, k, v) -> b.setHeader(k, v));
        HttpRequest.Builder builder = HttpRequest.newBuilder(URI.create(stripSlash(source.url()) + path))
                .timeout(TIMEOUT)
                .GET();
        ctx.setCarrier(builder);
        ctx.setRemoteServiceName(source.name());
        Observation obs = Observation.createNotStarted(OBSERVATION, () -> ctx, observations)
                .contextualName("GET " + route)
                .lowCardinalityKeyValue("gateway.source", source.name())
                .lowCardinalityKeyValue("http.route", route)
                .start();
        try (Observation.Scope ignored = obs.openScope()) {
            // The token is read on every call, so a rotated Secret takes effect without a restart.
            String token = Files.readString(Path.of(source.tokenFile())).strip();
            HttpRequest req = builder.header("Authorization", "Bearer " + token).build();
            HttpResponse<byte[]> resp = http.send(req, HttpResponse.BodyHandlers.ofByteArray());
            ctx.setResponse(resp);
            obs.highCardinalityKeyValue("http.response.status_code", Integer.toString(resp.statusCode()));
            if (resp.statusCode() != 200) {
                throw new GatewayUnavailableException(source.name() + route + " answered " + resp.statusCode());
            }
            return json.readValue(resp.body(), type);
        } catch (IOException e) {
            obs.error(e);
            throw new UncheckedIOException("read " + source.name(), e);
        } catch (InterruptedException e) {
            obs.error(e);
            Thread.currentThread().interrupt();
            throw new IllegalStateException("interrupted reading " + source.name(), e);
        } catch (RuntimeException e) {
            obs.error(e);
            throw e;
        } finally {
            obs.stop();
        }
    }

    private static String enc(String s) {
        return URLEncoder.encode(s, StandardCharsets.UTF_8);
    }

    private static String stripSlash(String url) {
        return url.endsWith("/") ? url.substring(0, url.length() - 1) : url;
    }

    /** The gateway answered, and not with the ledger. */
    public static class GatewayUnavailableException extends RuntimeException {
        public GatewayUnavailableException(String message) {
            super(message);
        }
    }
}
