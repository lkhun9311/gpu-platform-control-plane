package io.github.lkhun9311.gpuaas.controlapi.usage.persistence;

import io.github.lkhun9311.gpuaas.controlapi.usage.UsageWindow;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.CachedInputQuery;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

/** The Postgres side of {@link CachedInputQuery}, over the rows UsageLedger.totals sums. */
@Repository
public class JdbcCachedInput implements CachedInputQuery {

    private final JdbcClient jdbc;

    public JdbcCachedInput(JdbcClient jdbc) {
        this.jdbc = jdbc;
    }

    /** One statement, so that both counts of rows are of the same moment while a pull adds to them. */
    @Override
    public CachedInput cachedInput(String tenant, UsageWindow window) {
        return jdbc.sql("""
                SELECT COUNT(cached_input_tokens), COUNT(*) - COUNT(cached_input_tokens),
                    (SUM(input_tokens) FILTER (WHERE cached_input_tokens IS NOT NULL))::bigint,
                    SUM(cached_input_tokens)::bigint
                FROM usage_ledger WHERE tenant_id = ? AND ended_at >= ? AND ended_at < ?""")
                .params(tenant, window.from(), window.to())
                .query((rs, i) -> new CachedInput(rs.getLong(1), rs.getLong(2), rs.getObject(3, Long.class),
                        rs.getObject(4, Long.class)))
                .single();
    }
}
