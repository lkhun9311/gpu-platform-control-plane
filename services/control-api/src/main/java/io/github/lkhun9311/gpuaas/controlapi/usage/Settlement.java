package io.github.lkhun9311.gpuaas.controlapi.usage;

import java.math.BigDecimal;
import java.time.OffsetDateTime;

/**
 * A decision as it was stored: on the gap that source and gapKey name, or on uncountedRequests, and never on both.
 *
 * @param adjustment what to add to the tenant's bill for the window, or to take off it, in unit
 */
public record Settlement(
        long id,
        String tenant,
        OffsetDateTime from,
        OffsetDateTime to,
        String source,
        String gapKey,
        Long uncountedRequests,
        BigDecimal adjustment,
        String unit,
        String reason,
        String settledBy,
        OffsetDateTime settledAt) {

    public boolean settles(UsageGap gap) {
        return gap.source().equals(source) && gap.key().equals(gapKey);
    }
}
