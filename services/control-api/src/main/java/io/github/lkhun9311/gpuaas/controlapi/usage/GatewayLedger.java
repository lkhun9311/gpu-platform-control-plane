package io.github.lkhun9311.gpuaas.controlapi.usage;

import com.fasterxml.jackson.annotation.JsonIgnoreProperties;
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
            String endedAt) {}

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
