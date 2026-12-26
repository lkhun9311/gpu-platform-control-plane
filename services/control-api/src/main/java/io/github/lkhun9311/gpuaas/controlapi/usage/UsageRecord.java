package io.github.lkhun9311.gpuaas.controlapi.usage;

import java.math.BigDecimal;
import java.time.OffsetDateTime;

/**
 * One ledger row as a reader of a tenant's usage sees it.
 *
 * @param accuracy how the gateway's meter knew the tokens: engine_final, engine_partial, estimated or unknown; a reader
 *     that prices rows needs it, because only engine_final is an exact count
 * @param costUsd null when the gateway knew no price for the row
 * @param traceId the W3C trace id of the request's sampled span, empty when it had none, so a reader can find the trace
 */
public record UsageRecord(
        String entryId,
        String source,
        String requestId,
        String model,
        int status,
        String outcome,
        String accuracy,
        long inputTokens,
        long outputTokens,
        BigDecimal costUsd,
        OffsetDateTime startedAt,
        OffsetDateTime endedAt,
        String traceId) {

    public UsageRecord {
        traceId = traceId == null ? "" : traceId;
    }

    /** A record with no trace id. */
    public UsageRecord(String entryId, String source, String requestId, String model, int status, String outcome,
            String accuracy, long inputTokens, long outputTokens, BigDecimal costUsd, OffsetDateTime startedAt,
            OffsetDateTime endedAt) {
        this(entryId, source, requestId, model, status, outcome, accuracy, inputTokens, outputTokens, costUsd, startedAt,
                endedAt, "");
    }

    /** Where this row sits in the read order, so the next page, or a later resumed read, starts after it. */
    public UsagePosition position() {
        return new UsagePosition(endedAt, entryId);
    }
}
