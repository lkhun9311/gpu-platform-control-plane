package io.github.lkhun9311.gpuaas.controlapi.tenant.persistence;

import io.github.lkhun9311.gpuaas.controlapi.tenant.port.TenantBudgetUseCase;
import io.github.lkhun9311.gpuaas.controlapi.tenant.port.TenantBudgets;
import java.math.BigDecimal;
import java.time.OffsetDateTime;
import java.util.Optional;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

/** The Postgres side of {@link TenantBudgets}. */
@Repository
public class JdbcTenantBudgets implements TenantBudgets {

    private final JdbcClient jdbc;

    public JdbcTenantBudgets(JdbcClient jdbc) {
        this.jdbc = jdbc;
    }

    /** The tenant's own row, because a budget that is not there has none to lock; rows that refer to the tenant can still be added. */
    @Override
    public void hold(String tenant) {
        jdbc.sql("SELECT 1 FROM tenants WHERE id = ? FOR NO KEY UPDATE").param(tenant).query(Integer.class).optional();
    }

    @Override
    public Optional<TenantBudgetUseCase.Budget> find(String tenant) {
        return jdbc.sql("SELECT tenant_id, monthly_usd, set_at FROM tenant_budgets WHERE tenant_id = ?")
                .param(tenant)
                .query((rs, i) -> new TenantBudgetUseCase.Budget(rs.getString(1), rs.getBigDecimal(2),
                        rs.getObject(3, OffsetDateTime.class)))
                .optional();
    }

    @Override
    public void put(String tenant, BigDecimal monthlyUsd) {
        jdbc.sql("""
                INSERT INTO tenant_budgets (tenant_id, monthly_usd) VALUES (?, ?)
                ON CONFLICT (tenant_id) DO UPDATE SET monthly_usd = EXCLUDED.monthly_usd, set_at = now()""")
                .params(tenant, monthlyUsd)
                .update();
    }

    @Override
    public void remove(String tenant) {
        jdbc.sql("DELETE FROM tenant_budgets WHERE tenant_id = ?").param(tenant).update();
    }
}
