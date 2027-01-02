package io.github.lkhun9311.gpuaas.controlapi.usage;

import com.fasterxml.jackson.annotation.JsonIgnoreProperties;
import com.fasterxml.jackson.annotation.JsonInclude;
import java.math.BigDecimal;
import java.util.List;

/** The shapes the gateway's metrics port answers; they mirror internal/usage/export.go and api.go. */
public final class GatewayLedger {

    private GatewayLedger() {}

    /** One row of a gateway ledger, as /usage/records serves it. */
    @JsonIgnoreProperties(ignoreUnknown = true)
    public record Row(
            long seq,
            String entryId,
            String requestId,
            String tenant,
            String model,
            int status,
            String outcome,
            String cutShort,
            String accuracy,
            long inputTokens,
            long outputTokens,
            long contentEvents,
            BigDecimal costUSD,
            String priceSource,
            String startedAt,
            String endedAt,
            // Written back only when set, as the gateway's export leaves it out of a row with no trace.
            @JsonInclude(JsonInclude.Include.NON_EMPTY) String traceId,
            // Null when the engine did not report it or the gateway is too old to, which is not the same as 0.
            @JsonInclude(JsonInclude.Include.NON_NULL) Long cachedInputTokens) {

        /** A row read from a gateway older than the ledger's trace id, or one whose request had no sampled trace. */
        public Row {
            traceId = traceId == null ? "" : traceId;
        }

        /** A row whose engine reported no cached input count. */
        public Row(long seq, String entryId, String requestId, String tenant, String model, int status, String outcome,
                String cutShort, String accuracy, long inputTokens, long outputTokens, long contentEvents,
                BigDecimal costUSD, String priceSource, String startedAt, String endedAt, String traceId) {
            this(seq, entryId, requestId, tenant, model, status, outcome, cutShort, accuracy, inputTokens, outputTokens,
                    contentEvents, costUSD, priceSource, startedAt, endedAt, traceId, null);
        }

        /** A row with no trace id, the shape every row had before the gateway recorded one. */
        public Row(long seq, String entryId, String requestId, String tenant, String model, int status, String outcome,
                String cutShort, String accuracy, long inputTokens, long outputTokens, long contentEvents,
                BigDecimal costUSD, String priceSource, String startedAt, String endedAt) {
            this(seq, entryId, requestId, tenant, model, status, outcome, cutShort, accuracy, inputTokens, outputTokens,
                    contentEvents, costUSD, priceSource, startedAt, endedAt, "", null);
        }
    }

    /**
     * One page of /usage/records.
     *
     * @param watermark the gateway's own completeness mark, read before the page's snapshot: every record the gateway was
     *     given that ended before it is in the file or counted lost; null when the gateway cannot vouch for one, or is
     *     too old to send it
     * @param losses spans the file itself cannot vouch for; empty from a gateway too old to keep them
     * @param createdAt when the file was first opened, or null from a gateway too old to send it
     */
    @JsonIgnoreProperties(ignoreUnknown = true)
    public record Page(
            String ledgerId, long maxSeq, List<Row> records, String watermark, List<Loss> losses, String createdAt) {
        public Page {
            records = records == null ? List.of() : List.copyOf(records);
            // A gateway older than the loss rows sends none, which is not a claim that nothing was lost; the puller
            // still records a gap whenever the file itself is replaced.
            losses = losses == null ? List.of() : List.copyOf(losses);
        }
    }

    /**
     * A span the gateway's file cannot vouch for: records that ended in [from, to) may be missing from it.
     *
     * @param id the loss's id within its ledger file, so each is recorded once however often it is sent
     * @param records how many were lost, or -1 when nobody counted, as after the gateway process was killed
     */
    @JsonIgnoreProperties(ignoreUnknown = true)
    public record Loss(long id, String from, String to, long records, String reason) {}

    /** One tenant's totals in the gateway's /usage report. */
    @JsonIgnoreProperties(ignoreUnknown = true)
    public record TenantTotals(String tenant, long requests, long inputTokens, long outputTokens) {}

    /** The part of the gateway's /usage report that reconciliation compares. */
    @JsonIgnoreProperties(ignoreUnknown = true)
    public record Report(long lostRecords, List<TenantTotals> tenants) {
        public Report {
            tenants = tenants == null ? List.of() : List.copyOf(tenants);
        }
    }
}
