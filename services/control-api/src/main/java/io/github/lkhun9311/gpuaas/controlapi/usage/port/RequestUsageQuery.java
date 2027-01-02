package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import java.math.BigDecimal;
import java.time.OffsetDateTime;
import java.util.List;

/** What the ledger copy knows of one request id, for explaining a failed request. */
public interface RequestUsageQuery {

    /**
     * One handling of the request; a retry with the same id is a second one.
     *
     * @param cachedInputTokens how many of inputTokens came from the engine's prefix cache, or null when it did not say
     */
    record Entry(String entryId, String source, String tenant, String model, int status, String outcome,
            String cutShort, String accuracy, long inputTokens, long outputTokens, BigDecimal costUsd,
            OffsetDateTime startedAt, OffsetDateTime endedAt, String traceId, Long cachedInputTokens) {}

    /** A span the source cannot vouch for; {@code to} is null while it is still open. */
    record Gap(OffsetDateTime from, OffsetDateTime to, String reason) {}

    /**
     * How far one source can be believed.
     *
     * @param caughtUpAt rows that ended before this are in the ledger, except in a gap; null when that is not known
     */
    record SourceState(String source, OffsetDateTime caughtUpAt, List<Gap> gaps) {}

    /**
     * The rows and, beside them, how complete they are, so that no row is not read as nothing happened.
     *
     * @param truncated more entries share the id than one answer holds
     * @param sources every source the ledger was ever told of, those no longer configured included
     */
    record RequestUsage(String requestId, List<Entry> entries, boolean truncated, List<SourceState> sources) {}

    /**
     * Every handling of a request id.
     *
     * @param tenant only this tenant's handlings, or null for all, which only an administrator may ask
     * @param entryId only this handling, or null for all; it is part of the search, so the answer's limit cannot hide it
     */
    RequestUsage byRequest(String tenant, String requestId, String entryId);
}
