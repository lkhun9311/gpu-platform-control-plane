package io.github.lkhun9311.gpuaas.controlapi.tenant.port;

import java.math.BigDecimal;
import java.util.Optional;

/** Where budgets are kept. */
public interface TenantBudgets {

    /** Holds other changes of the tenant's budget back until the transaction ends, also when it has none. */
    void hold(String tenant);

    Optional<TenantBudgetUseCase.Budget> find(String tenant);

    void put(String tenant, BigDecimal monthlyUsd);

    void remove(String tenant);
}
