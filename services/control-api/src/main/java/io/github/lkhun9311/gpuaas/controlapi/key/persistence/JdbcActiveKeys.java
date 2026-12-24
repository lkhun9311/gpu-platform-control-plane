package io.github.lkhun9311.gpuaas.controlapi.key.persistence;

import io.github.lkhun9311.gpuaas.controlapi.key.port.ActiveKeys;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

/** The Postgres side of {@link ActiveKeys}. */
@Repository
public class JdbcActiveKeys implements ActiveKeys {

    private final JdbcClient jdbc;

    public JdbcActiveKeys(JdbcClient jdbc) {
        this.jdbc = jdbc;
    }

    @Override
    public Counts count(String tenant) {
        return jdbc.sql("""
                SELECT count(*) FILTER (WHERE tenant_id = ?), count(*) FROM api_keys WHERE status = 'active'""")
                .param(tenant)
                .query((rs, n) -> new Counts(rs.getLong(1), rs.getLong(2)))
                .single();
    }
}
