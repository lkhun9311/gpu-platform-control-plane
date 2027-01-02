package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import io.github.lkhun9311.gpuaas.controlapi.usage.Settlement;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageLedger;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePosition;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageRecord;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageWindow;
import java.time.OffsetDateTime;
import java.util.List;

/** Reads one tenant's usage from the ledger copy. */
public interface TenantUsageQuery {

    record TenantUsage(String tenant, OffsetDateTime from, OffsetDateTime to, UsageLedger.Totals totals,
            CachedInputQuery.CachedInput cachedInput) {}

    /**
     * Totals with the ledger's completeness mark beside them.
     *
     * @param ingestedThrough rows that ended before this are all in the ledger; null when that is not known
     * @param settledThrough what ingestedThrough would be if the gaps that settlements name counted as complete, which is
     *     a decision and not evidence; null when no settled gap holds ingestedThrough back
     * @param settlements every decision settledThrough needs, and every one on uncounted requests of this window
     */
    record MarkedUsage(TenantUsage usage, OffsetDateTime ingestedThrough, OffsetDateTime settledThrough,
            List<Settlement> settlements) {}

    /**
     * Totals of the tenant's rows that ended in [from, to).
     *
     * @param from null for a day before {@code to}
     * @param to null for now
     * @throws io.github.lkhun9311.gpuaas.controlapi.tenant.TenantNotFoundException for an absent tenant
     * @throws io.github.lkhun9311.gpuaas.controlapi.usage.InvalidWindowException for a window UsageWindow refuses
     */
    TenantUsage usage(String tenant, OffsetDateTime from, OffsetDateTime to);

    /**
     * {@link #usage} and the completeness mark, the mark read first.
     * A mark is written only after the rows it covers committed, so totals read after it include every row it covers;
     * read the other way round, a pull landing in between would vouch for rows the totals missed.
     */
    MarkedUsage markedUsage(String tenant, OffsetDateTime from, OffsetDateTime to);

    /**
     * One page of the tenant's rows in a window the caller resolved once with {@link UsageWindow#of}, so every page of
     * one read covers the same window even when its end was "now".
     *
     * @param after the position of the last row already read, by this read or by an earlier one being resumed, or null
     *     for the first page
     * @throws io.github.lkhun9311.gpuaas.controlapi.tenant.TenantNotFoundException for an absent tenant
     */
    List<UsageRecord> records(String tenant, UsageWindow window, UsagePosition after, int limit);
}
