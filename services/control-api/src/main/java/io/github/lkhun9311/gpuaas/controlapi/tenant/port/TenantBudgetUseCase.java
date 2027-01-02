package io.github.lkhun9311.gpuaas.controlapi.tenant.port;

import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.math.BigDecimal;
import java.time.OffsetDateTime;

/** What a tenant plans to spend in a month, which is shown to its people and enforced nowhere. */
public interface TenantBudgetUseCase {

    /** @param monthlyUsd for one calendar month in UTC, or null when the tenant has no budget, and setAt with it */
    record Budget(String tenant, BigDecimal monthlyUsd, OffsetDateTime setAt) {}

    /** @throws io.github.lkhun9311.gpuaas.controlapi.tenant.TenantNotFoundException for an absent tenant */
    Budget budget(String tenant);

    /**
     * @param monthlyUsd the new amount, or null to take the budget away
     * @throws io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException for an amount that is not a budget
     */
    Budget set(Caller caller, String tenant, BigDecimal monthlyUsd);
}
