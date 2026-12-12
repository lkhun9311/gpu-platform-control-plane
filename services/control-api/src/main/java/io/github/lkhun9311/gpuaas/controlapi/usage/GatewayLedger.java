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
            @JsonInclude(JsonInclude.Include.NON_EMPTY) String traceId) {

        /** A row read from a gateway older than the ledger's trace id, or one whose request had no sampled trace. */
        public Row {
            traceId = traceId == null ? "" : traceId;
        }

        /** A row with no trace id, the shape every row had before the gateway recorded one. */
        public Row(long seq, String entryId, String requestId, String tenant, String model, int status, String outcome,
                String cutShort, String accuracy, long inputTokens, long outputTokens, long contentEvents,
                BigDecimal costUSD, String priceSource, String startedAt, String endedAt) {
            this(seq, entryId, requestId, tenant, model, status, outcome, cutShort, accuracy, inputTokens, outputTokens,
                    contentEvents, costUSD, priceSource, startedAt, endedAt, "");
        }
    }

    /**
     * One page of /usage/records.
     *
     * @param watermark the gateway's own completeness mark, read before the page's snapshot: every record the gateway was
     *     given that ended before it is in the file or counted lost; null when the gateway cannot vouch for one, or is
     *     too old to send it
     */
    @JsonIgnoreProperties(ignoreUnknown = true)
    public record Page(String ledgerId, long maxSeq, List<Row> records, String watermark) {
        public Page {
            records = records == null ? List.of() : List.copyOf(records);
        }
    }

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
