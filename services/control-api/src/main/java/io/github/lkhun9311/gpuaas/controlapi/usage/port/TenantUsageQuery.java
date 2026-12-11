package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import io.github.lkhun9311.gpuaas.controlapi.usage.UsageLedger;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageRecord;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageWindow;
import java.time.OffsetDateTime;
import java.util.List;

/** Reads one tenant's usage from the ledger copy. */
public interface TenantUsageQuery {

    record TenantUsage(String tenant, OffsetDateTime from, OffsetDateTime to, UsageLedger.Totals totals) {}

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
     * One page of the tenant's rows in a window the caller resolved once with {@link UsageWindow#of}, so every page of
     * one read covers the same window even when its end was "now".
     *
     * @param after the last row of the previous page, or null for the first
     * @throws io.github.lkhun9311.gpuaas.controlapi.tenant.TenantNotFoundException for an absent tenant
     */
    List<UsageRecord> records(String tenant, UsageWindow window, UsageRecord after, int limit);
}
