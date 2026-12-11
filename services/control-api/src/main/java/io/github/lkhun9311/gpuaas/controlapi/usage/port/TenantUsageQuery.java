package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import io.github.lkhun9311.gpuaas.controlapi.usage.UsageLedger;
import java.time.OffsetDateTime;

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
}
