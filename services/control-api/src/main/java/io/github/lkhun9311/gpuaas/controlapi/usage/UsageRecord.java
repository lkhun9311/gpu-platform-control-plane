package io.github.lkhun9311.gpuaas.controlapi.usage;

import java.math.BigDecimal;
import java.time.OffsetDateTime;

/**
 * One ledger row as a reader of a tenant's usage sees it.
 *
 * @param costUsd null when the gateway knew no price for the row
 */
public record UsageRecord(
        String entryId,
        String source,
        String requestId,
        String model,
        int status,
        String outcome,
        long inputTokens,
        long outputTokens,
        BigDecimal costUsd,
        OffsetDateTime startedAt,
        OffsetDateTime endedAt) {

    /** Where this row sits in the read order, so the next page, or a later resumed read, starts after it. */
    public UsagePosition position() {
        return new UsagePosition(endedAt, entryId);
    }
}
