package io.github.lkhun9311.gpuaas.controlapi.tenant;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.port.TenantBudgetUseCase;
import io.github.lkhun9311.gpuaas.controlapi.tenant.port.TenantBudgets;
import java.math.BigDecimal;
import java.util.Map;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

/** Reads and changes a tenant's monthly budget; no request is refused by one. */
@Service
public class TenantBudgetService implements TenantBudgetUseCase {

    /** The table's own bounds, repeated so that another amount is a 400 and not a constraint failure. */
    private static final BigDecimal LEAST = new BigDecimal("0.01");
    private static final BigDecimal MOST = new BigDecimal("1000000000");

    private final TenantBudgets budgets;
    private final TenantService tenants;
    private final AuditLog audit;

    public TenantBudgetService(TenantBudgets budgets, TenantService tenants, AuditLog audit) {
        this.budgets = budgets;
        this.tenants = tenants;
        this.audit = audit;
    }

    @Override
    public Budget budget(String tenant) {
        tenants.require(tenant);
        return budgets.find(tenant).orElseGet(() -> new Budget(tenant, null, null));
    }

    @Override
    @Transactional
    public Budget set(Caller caller, String tenant, BigDecimal monthlyUsd) {
        tenants.require(tenant);
        // What is read back and logged below must be this change and not one that came right after it.
        budgets.hold(tenant);
        if (monthlyUsd == null) {
            budgets.remove(tenant);
        } else {
            budgets.put(tenant, cents(monthlyUsd));
        }
        Budget now = budget(tenant);
        // Text and not a number, so that whoever reads the log gets the cents as they were set.
        audit.record(caller, "budget.set", tenant, "tenant_budget", tenant,
                Map.of("monthlyUsd", now.monthlyUsd() == null ? "" : now.monthlyUsd().toPlainString()));
        return now;
    }

    private static BigDecimal cents(BigDecimal asked) {
        // The size is looked at first, because an amount such as 1e999999999 would be written out to be rescaled.
        if (asked.compareTo(LEAST) < 0 || asked.compareTo(MOST) > 0 || asked.stripTrailingZeros().scale() > 2) {
            throw new InvalidRequestException("monthlyUsd is from " + LEAST + " to " + MOST + ", in whole cents");
        }
        return asked.setScale(2);
    }
}
