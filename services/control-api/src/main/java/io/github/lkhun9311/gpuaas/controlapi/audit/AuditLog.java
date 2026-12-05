package io.github.lkhun9311.gpuaas.controlapi.audit;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Map;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Component;
import org.springframework.transaction.annotation.Propagation;
import org.springframework.transaction.annotation.Transactional;

/**
 * The append-only record of every change made through the API.
 *
 * <p>An entry is written in the caller's transaction, so a change and its entry commit or roll back together.
 */
@Component
public class AuditLog {

    /** One entry as the API returns it. */
    public record Entry(
            long id,
            OffsetDateTime at,
            String actor,
            String actorRole,
            String action,
            String tenantId,
            String targetType,
            String targetId,
            String detail) {}

    private final JdbcClient jdbc;
    private final ObjectMapper json;

    public AuditLog(JdbcClient jdbc, ObjectMapper json) {
        this.jdbc = jdbc;
        this.json = json;
    }

    @Transactional(propagation = Propagation.MANDATORY)
    public void record(Caller actor, String action, String tenantId, String targetType, String targetId,
            Map<String, ?> detail) {
        String body;
        try {
            body = json.writeValueAsString(detail);
        } catch (JsonProcessingException e) {
            throw new IllegalArgumentException("audit detail is not JSON", e);
        }
        jdbc.sql("""
                INSERT INTO audit_log (actor, actor_role, action, tenant_id, target_type, target_id, detail)
                VALUES (?, ?, ?, ?, ?, ?, CAST(? AS jsonb))""")
                .params(actor.name(), actor.role().name(), action, tenantId, targetType, targetId, body)
                .update();
    }

    public List<Entry> list(String tenantId, long afterId, int limit) {
        return jdbc.sql("""
                SELECT id, at, actor, actor_role, action, tenant_id, target_type, target_id, detail::text AS detail
                FROM audit_log
                WHERE id > :after AND (CAST(:tenant AS text) IS NULL OR tenant_id = :tenant)
                ORDER BY id LIMIT :limit""")
                .param("after", afterId)
                .param("tenant", tenantId)
                .param("limit", limit)
                .query(Entry.class)
                .list();
    }
}
