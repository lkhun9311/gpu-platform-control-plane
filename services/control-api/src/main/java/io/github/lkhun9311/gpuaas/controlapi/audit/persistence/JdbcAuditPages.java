package io.github.lkhun9311.gpuaas.controlapi.audit.persistence;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.audit.port.AuditPages;
import java.util.List;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Component;

@Component
class JdbcAuditPages implements AuditPages {

    private final JdbcClient jdbc;

    JdbcAuditPages(JdbcClient jdbc) {
        this.jdbc = jdbc;
    }

    // The count and the rows come from one statement, so an entry that commits meanwhile is in neither.
    @Override
    public List<Row> ofTenant(String tenant, List<String> actions, long before, int limit) {
        return jdbc.sql("""
                WITH total AS MATERIALIZED (SELECT count(*) AS n FROM audit_log WHERE tenant_id = :tenant),
                newest AS (SELECT at, actor, actor_role, action, target_id, detail, row_number() OVER (ORDER BY id DESC) AS back
                           FROM audit_log WHERE tenant_id = :tenant)
                SELECT n - back + 1 AS position, at, actor, actor_role, action, target_id, detail::text AS detail
                FROM newest, total
                WHERE n - back + 1 < :before AND action IN (:actions)
                ORDER BY back LIMIT :limit""")
                .param("tenant", tenant)
                .param("actions", actions)
                .param("before", before)
                .param("limit", limit)
                .query(Row.class)
                .list();
    }

    @Override
    public List<AuditLog.Entry> ofEveryone(long before, int limit) {
        return jdbc.sql("""
                SELECT id, at, actor, actor_role, action, tenant_id, target_type, target_id, detail::text AS detail
                FROM audit_log WHERE id < :before ORDER BY id DESC LIMIT :limit""")
                .param("before", before)
                .param("limit", limit)
                .query(AuditLog.Entry.class)
                .list();
    }
}
