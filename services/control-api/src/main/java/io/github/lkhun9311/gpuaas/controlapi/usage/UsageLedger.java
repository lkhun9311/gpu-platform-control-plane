package io.github.lkhun9311.gpuaas.controlapi.usage;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.ObjectMapper;
import java.math.BigDecimal;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Objects;
import java.util.Optional;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

/**
 * The append-only copy of the gateways' usage ledgers.
 *
 * <p>Every row is keyed by the entry id the gateway minted for one handling of one request.
 * A row that arrives twice, from a replayed page or a retried pull, inserts nothing the second time, and the order
 * rows arrive in changes nothing, because every total is a sum over distinct entries.
 */
@Service
public class UsageLedger {

    /** Where a source was read up to. */
    public record Cursor(String source, String ledgerId, long lastSeq, int resets) {}

    /** What one append did. */
    public record Appended(int inserted, int duplicates, int conflicts) {}

    /** Totals over a set of rows. */
    public record Totals(long requests, long inputTokens, long outputTokens, BigDecimal costUsd) {}

    /** One tenant's totals. */
    public record TenantTotals(String tenant, long requests, long inputTokens, long outputTokens) {}

    private static final Logger log = LoggerFactory.getLogger(UsageLedger.class);

    private final JdbcClient jdbc;
    private final ObjectMapper json;

    public UsageLedger(JdbcClient jdbc, ObjectMapper json) {
        this.jdbc = jdbc;
        this.json = json;
    }

    public Optional<Cursor> cursor(String source) {
        return jdbc.sql("SELECT source, ledger_id, last_seq, resets FROM ingest_cursors WHERE source = ?")
                .param(source)
                .query(Cursor.class)
                .optional();
    }

    /**
     * Appends a page and moves the source's cursor in one transaction, so a crash between the two cannot leave rows
     * the cursor says were never read, or a cursor past rows that were never written.
     *
     * @param expected the cursor this page was read from; if another reader moved it meanwhile, nothing is written
     * @return empty when the cursor had moved, so the caller reads again from where it now is
     */
    @Transactional
    public Optional<Appended> appendPage(String source, Cursor expected, GatewayLedger.Page page, boolean reset) {
        Optional<Cursor> now = jdbc.sql(
                        "SELECT source, ledger_id, last_seq, resets FROM ingest_cursors WHERE source = ? FOR UPDATE")
                .param(source)
                .query(Cursor.class)
                .optional();
        if (!Objects.equals(now.orElse(null), expected)) {
            return Optional.empty();
        }
        Appended a = append(source, page.ledgerId(), page.records());
        long last = reset ? 0 : expected == null ? 0 : expected.lastSeq();
        for (GatewayLedger.Row r : page.records()) {
            last = Math.max(last, r.seq());
        }
        int resets = (expected == null ? 0 : expected.resets()) + (reset ? 1 : 0);
        jdbc.sql("""
                INSERT INTO ingest_cursors (source, ledger_id, last_seq, resets, updated_at) VALUES (?, ?, ?, ?, now())
                ON CONFLICT (source) DO UPDATE
                SET ledger_id = EXCLUDED.ledger_id, last_seq = EXCLUDED.last_seq, resets = EXCLUDED.resets,
                    updated_at = now()""")
                .params(source, page.ledgerId(), last, resets)
                .update();
        return Optional.of(a);
    }

    /**
     * Appends rows in any order and any number of times.
     * A repeat of an entry with the same content is a duplicate and is dropped.
     * A repeat with different content is a conflict: the first copy stays and the second is kept beside it for
     * reconciliation, because the ledger is never rewritten.
     */
    @Transactional
    public Appended append(String source, String ledgerId, List<GatewayLedger.Row> rows) {
        int inserted = 0;
        int duplicates = 0;
        int conflicts = 0;
        for (GatewayLedger.Row r : rows) {
            int n = jdbc.sql("""
                    INSERT INTO usage_ledger (entry_id, source, ledger_id, seq, request_id, tenant_id, model, status,
                        outcome, cut_short, accuracy, input_tokens, output_tokens, content_events, cost_usd,
                        price_source, started_at, ended_at, trace_id, cached_input_tokens)
                    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                    ON CONFLICT (entry_id) DO NOTHING""")
                    .params(r.entryId(), source, ledgerId, r.seq(), r.requestId(), r.tenant(), r.model(), r.status(),
                            r.outcome(), r.cutShort(), r.accuracy(), r.inputTokens(), r.outputTokens(),
                            r.contentEvents(), r.costUSD(), r.priceSource(), OffsetDateTime.parse(r.startedAt()),
                            OffsetDateTime.parse(r.endedAt()), r.traceId(), r.cachedInputTokens())
                    .update();
            if (n == 1) {
                inserted++;
            } else if (sameAsStored(r)) {
                duplicates++;
            } else {
                conflicts++;
                // The ids and not the row, so the line joins the request's others and carries nothing else of it.
                log.atWarn()
                        .addKeyValue("request_id", LoggedRequestId.ofLedger(r.requestId()))
                        .addKeyValue("trace_id", r.traceId())
                        .addKeyValue("tenant", r.tenant())
                        .addKeyValue("entry_id", r.entryId())
                        .log("a second copy of a usage row disagrees with the first; the first stays");
                jdbc.sql("INSERT INTO usage_conflicts (entry_id, source, received) VALUES (?, ?, CAST(? AS jsonb))")
                        .params(r.entryId(), source, toJson(r))
                        .update();
            }
        }
        return new Appended(inserted, duplicates, conflicts);
    }

    /** Totals of the rows that ended in [from, to), the window the gateway's own report uses. */
    public Totals totals(String tenant, OffsetDateTime from, OffsetDateTime to) {
        return jdbc.sql("""
                SELECT COUNT(*), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0), SUM(cost_usd)
                FROM usage_ledger WHERE tenant_id = ? AND ended_at >= ? AND ended_at < ?""")
                .params(tenant, from, to)
                .query((rs, i) -> new Totals(rs.getLong(1), rs.getLong(2), rs.getLong(3), rs.getBigDecimal(4)))
                .single();
    }

    public List<TenantTotals> bySource(String source, OffsetDateTime from, OffsetDateTime to) {
        return jdbc.sql("""
                SELECT tenant_id, COUNT(*), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0)
                FROM usage_ledger WHERE source = ? AND ended_at >= ? AND ended_at < ?
                GROUP BY tenant_id ORDER BY tenant_id""")
                .params(source, from, to)
                .query((rs, i) -> new TenantTotals(rs.getString(1), rs.getLong(2), rs.getLong(3), rs.getLong(4)))
                .list();
    }

    public long conflicts(String source) {
        return jdbc.sql("SELECT COUNT(*) FROM usage_conflicts WHERE source = ?").param(source).query(Long.class).single();
    }

    /**
     * Compares every content field; only where the row was read from (source, ledger id, seq) may differ.
     * A copy that moved its timestamps would land in another reconciliation window, so it is a conflict too.
     * The times are compared after the same microsecond rounding the stored copy went through.
     * The cached input count differs only when both copies have one.
     * A copy without it came through a gateway or a control API from before the count, and says nothing against the other.
     */
    private boolean sameAsStored(GatewayLedger.Row r) {
        return jdbc.sql("""
                SELECT request_id = ? AND tenant_id = ? AND model = ? AND status = ? AND outcome = ?
                    AND cut_short = ? AND accuracy = ? AND input_tokens = ? AND output_tokens = ?
                    AND content_events = ? AND cost_usd IS NOT DISTINCT FROM CAST(? AS numeric(20, 12))
                    AND price_source = ? AND started_at = CAST(? AS timestamptz) AND ended_at = CAST(? AS timestamptz)
                    AND trace_id = ? AND COALESCE(cached_input_tokens = CAST(? AS bigint), true)
                FROM usage_ledger WHERE entry_id = ?""")
                .params(r.requestId(), r.tenant(), r.model(), r.status(), r.outcome(), r.cutShort(), r.accuracy(),
                        r.inputTokens(), r.outputTokens(), r.contentEvents(), r.costUSD(), r.priceSource(),
                        OffsetDateTime.parse(r.startedAt()), OffsetDateTime.parse(r.endedAt()), r.traceId(),
                        r.cachedInputTokens(), r.entryId())
                .query(Boolean.class)
                .single();
    }

    private String toJson(GatewayLedger.Row r) {
        try {
            return json.writeValueAsString(r);
        } catch (JsonProcessingException e) {
            throw new IllegalArgumentException("usage row is not JSON", e);
        }
    }
}
