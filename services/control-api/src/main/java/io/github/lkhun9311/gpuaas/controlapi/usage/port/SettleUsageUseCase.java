package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.usage.Settlement;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageGap;
import java.math.BigDecimal;
import java.time.OffsetDateTime;
import java.util.List;

/** Lets a person decide what the ledger cannot establish, so that a billing window can be closed. */
public interface SettleUsageUseCase {

    /**
     * What a caller asks to settle: the gap that source and gapKey name, or uncountedRequests.
     *
     * @param uncountedRequests how many served requests without an engine count billing reported for the window; billing
     *     alone decides which requests those are, and uses the decision only while it still counts that many
     * @param from the start of the billing window, which must be the invoice's own
     */
    record Decision(
            String source,
            String gapKey,
            Long uncountedRequests,
            OffsetDateTime from,
            OffsetDateTime to,
            BigDecimal adjustment,
            String unit,
            String reason) {}

    /**
     * Stores the decision and its audit record together.
     *
     * @throws io.github.lkhun9311.gpuaas.controlapi.usage.SettlementConflictException when the gap has no end yet, or
     *     this window's gap was settled before
     * @throws io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException for an absent tenant, or a gap no configured
     *     source has
     * @throws io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException for a decision not stated in full, or a
     *     gap outside the window
     */
    Settlement settle(Caller caller, String tenant, Decision decision);

    /** The tenant's decisions for exactly this window. */
    List<Settlement> settlements(String tenant, OffsetDateTime from, OffsetDateTime to);

    /** The gaps that overlap the window, settled or not, by start. */
    List<UsageGap> gaps(String tenant, OffsetDateTime from, OffsetDateTime to);
}
