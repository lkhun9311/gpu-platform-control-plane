package io.github.lkhun9311.gpuaas.controlapi;

import com.fasterxml.jackson.databind.ObjectMapper;
import com.sun.net.httpserver.HttpServer;
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayLedger;
import java.io.IOException;
import java.io.UncheckedIOException;
import java.net.InetSocketAddress;
import java.net.URI;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.OffsetDateTime;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.atomic.AtomicInteger;

/**
 * A gateway metrics port serving /usage/records and /usage from an in-memory ledger, with the same cursor and window
 * semantics as internal/usage.
 *
 * <p>It also stands in for the gateway's recorder queue: a row given to {@link #queue} is not in the file yet, and holds
 * the page's watermark at its end time, as internal/usage's Recorder.Watermark does, until {@link #commitQueued}.
 */
public final class FakeGateway implements AutoCloseable {

    static final String TOKEN = "usage-token";

    private final HttpServer server;
    private final ObjectMapper json = new ObjectMapper();
    private final List<GatewayLedger.Row> rows = new ArrayList<>();
    /** Records the recorder was given and has not written: invisible to a page, and holding the watermark. */
    private final List<GatewayLedger.Row> queued = new ArrayList<>();
    /** The gateway's clock, which the watermark is when nothing is queued; null serves no watermark at all. */
    volatile OffsetDateTime now = OffsetDateTime.now(java.time.ZoneOffset.UTC);
    private String ledgerId = UUID.randomUUID().toString();
    /** When the file was first opened; early by default, so a test's first pull leaves no gap in its own times. */
    volatile String createdAt = "2000-01-01T00:00:00Z";
    /** The loss rows the file carries, served on every page as the gateway's export does. */
    final List<GatewayLedger.Loss> losses = new java.util.concurrent.CopyOnWriteArrayList<>();
    final AtomicInteger pageRequests = new AtomicInteger();
    /** When set, every page is served with its rows reversed and each row twice, as a misbehaving reader might see. */
    volatile boolean scramble;
    /** When not negative, page requests past this many are answered 503, as a gateway dying mid-pull would. */
    volatile int failAfterPages = -1;
    /** Run once, before the next page is read, as another reader acting while this one waits for its page. */
    volatile Runnable beforePage;
    /**
     * Per tenant, what the report adds to requests, input tokens and output tokens beyond the rows it exports.
     * A gateway whose two outputs disagree in one quantity is what a reconciliation exists to find.
     */
    final Map<String, long[]> reportSkew = new java.util.concurrent.ConcurrentHashMap<>();
    /** Each request's path and the traceparent it carried, or null, so a test can see what was propagated. */
    final List<String[]> traceparents = new java.util.concurrent.CopyOnWriteArrayList<>();

    public FakeGateway() {
        try {
            server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
        server.createContext("/usage/records", ex -> {
            traceparents.add(new String[] {"/usage/records", ex.getRequestHeaders().getFirst("traceparent")});
            if (!("Bearer " + TOKEN).equals(ex.getRequestHeaders().getFirst("Authorization"))) {
                ex.sendResponseHeaders(401, -1);
                ex.close();
                return;
            }
            if (pageRequests.incrementAndGet() > failAfterPages && failAfterPages >= 0) {
                ex.sendResponseHeaders(503, -1);
                ex.close();
                return;
            }
            Runnable before = beforePage;
            beforePage = null;
            if (before != null) {
                before.run();
            }
            Map<String, String> q = query(ex.getRequestURI());
            long after = Long.parseLong(q.getOrDefault("after", "0"));
            int limit = Integer.parseInt(q.getOrDefault("limit", "500"));
            GatewayLedger.Page page;
            synchronized (this) {
                List<GatewayLedger.Row> out = new ArrayList<>();
                for (GatewayLedger.Row r : rows) {
                    if (r.seq() > after && out.size() < limit) {
                        out.add(r);
                    }
                }
                if (scramble) {
                    List<GatewayLedger.Row> s = new ArrayList<>();
                    for (int i = out.size() - 1; i >= 0; i--) {
                        s.add(out.get(i));
                        s.add(out.get(i));
                    }
                    out = s;
                }
                page = new GatewayLedger.Page(ledgerId, rows.isEmpty() ? 0 : rows.get(rows.size() - 1).seq(), out,
                        watermark(), List.copyOf(losses), createdAt);
            }
            send(ex, json.writeValueAsBytes(page));
        });
        server.createContext("/usage", ex -> {
            traceparents.add(new String[] {"/usage", ex.getRequestHeaders().getFirst("traceparent")});
            Map<String, String> q = query(ex.getRequestURI());
            OffsetDateTime from = OffsetDateTime.parse(q.get("from"));
            OffsetDateTime to = OffsetDateTime.parse(q.get("to"));
            Map<String, long[]> t = new HashMap<>();
            synchronized (this) {
                for (GatewayLedger.Row r : rows) {
                    OffsetDateTime e = OffsetDateTime.parse(r.endedAt());
                    if (!e.isBefore(from) && e.isBefore(to)) {
                        long[] a = t.computeIfAbsent(r.tenant(), k -> new long[3]);
                        a[0]++;
                        a[1] += r.inputTokens();
                        a[2] += r.outputTokens();
                    }
                }
            }
            reportSkew.forEach((k, d) -> {
                long[] a = t.get(k);
                if (a != null) {
                    for (int i = 0; i < 3; i++) {
                        a[i] += d[i];
                    }
                }
            });
            List<GatewayLedger.TenantTotals> out = new ArrayList<>();
            t.forEach((k, a) -> out.add(new GatewayLedger.TenantTotals(k, a[0], a[1], a[2])));
            send(ex, json.writeValueAsBytes(new GatewayLedger.Report(0, out)));
        });
        server.start();
    }

    /** Appends a completed request the way the gateway's recorder would, with the next rowid. */
    public synchronized GatewayLedger.Row add(String tenant, long in, long out, OffsetDateTime endedAt) {
        return add(UUID.randomUUID().toString(), tenant, in, out, endedAt);
    }

    private GatewayLedger.Row add(String entryId, String tenant, long in, long out, OffsetDateTime endedAt) {
        long seq = rows.isEmpty() ? 1 : rows.get(rows.size() - 1).seq() + 1;
        GatewayLedger.Row r = new GatewayLedger.Row(seq, entryId, "rid-" + seq, tenant, "m", 200,
                "completed", "", "engine_final", in, out, 0, null, "", endedAt.minusSeconds(1).toString(),
                endedAt.toString());
        rows.add(r);
        return r;
    }

    /** Hands a completed request to the recorder without writing it, as a record still waiting in the queue is. */
    public synchronized GatewayLedger.Row queue(String tenant, long in, long out, OffsetDateTime endedAt) {
        GatewayLedger.Row r = new GatewayLedger.Row(0, UUID.randomUUID().toString(), "rid-q" + queued.size(), tenant, "m",
                200, "completed", "", "engine_final", in, out, 0, null, "", endedAt.minusSeconds(1).toString(),
                endedAt.toString());
        queued.add(r);
        return r;
    }

    /** Writes every queued record to the file, after whatever is there, as the recorder's writer eventually does. */
    public synchronized void commitQueued() {
        for (GatewayLedger.Row q : queued) {
            add(q.entryId(), q.tenant(), q.inputTokens(), q.outputTokens(), OffsetDateTime.parse(q.endedAt()));
        }
        queued.clear();
    }

    private synchronized String watermark() {
        OffsetDateTime w = now;
        if (w == null) {
            return null;
        }
        for (GatewayLedger.Row q : queued) {
            OffsetDateTime e = OffsetDateTime.parse(q.endedAt());
            if (e.isBefore(w)) {
                w = e;
            }
        }
        return w.toString();
    }

    /** The file's identity, as its pages carry it. */
    public synchronized String ledgerId() {
        return ledgerId;
    }

    /** The rows with seq in [from, to], as a page holding exactly those would carry them. */
    public synchronized List<GatewayLedger.Row> rows(long from, long to) {
        return rows.stream().filter(r -> r.seq() >= from && r.seq() <= to).toList();
    }

    /** Deletes the rows with seq in [from, to], as retention would, keeping the numbering of the rest. */
    public synchronized void prune(long from, long to) {
        rows.removeIf(r -> r.seq() >= from && r.seq() <= to);
    }

    /** Replaces the ledger file: a new identity, and rows numbered from 1 again. */
    public synchronized void replaceLedger(List<GatewayLedger.Row> keep) {
        ledgerId = UUID.randomUUID().toString();
        rows.clear();
        losses.clear();
        long seq = 1;
        for (GatewayLedger.Row r : keep) {
            rows.add(new GatewayLedger.Row(seq++, r.entryId(), r.requestId(), r.tenant(), r.model(), r.status(),
                    r.outcome(), r.cutShort(), r.accuracy(), r.inputTokens(), r.outputTokens(), r.contentEvents(),
                    r.costUSD(), r.priceSource(), r.startedAt(), r.endedAt()));
        }
    }

    /** Serves an empty file under an id given, as a volume brought back would. */
    public synchronized void switchLedger(String id) {
        replaceLedger(List.of());
        ledgerId = id;
    }

    public ControlApiProperties.Source source(String name, Path dir) {
        try {
            Path token = dir.resolve(name + ".token");
            Files.writeString(token, TOKEN + "\n");
            return new ControlApiProperties.Source(name, "http://127.0.0.1:" + server.getAddress().getPort(),
                    token.toString());
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
    }

    @Override
    public void close() {
        server.stop(0);
    }

    private static void send(com.sun.net.httpserver.HttpExchange ex, byte[] body) throws IOException {
        ex.getResponseHeaders().add("Content-Type", "application/json");
        ex.sendResponseHeaders(200, body.length);
        ex.getResponseBody().write(body);
        ex.close();
    }

    private static Map<String, String> query(URI uri) {
        Map<String, String> q = new HashMap<>();
        if (uri.getRawQuery() == null) {
            return q;
        }
        for (String kv : uri.getRawQuery().split("&")) {
            int i = kv.indexOf('=');
            q.put(java.net.URLDecoder.decode(kv.substring(0, i), StandardCharsets.UTF_8),
                    java.net.URLDecoder.decode(kv.substring(i + 1), StandardCharsets.UTF_8));
        }
        return q;
    }
}
