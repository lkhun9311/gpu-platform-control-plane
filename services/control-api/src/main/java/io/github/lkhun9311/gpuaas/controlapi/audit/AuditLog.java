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

    /**
     * The advisory lock every append takes: the bytes of "auditlog" as a number, so it is stable and names its use.
     * Any other writer of audit_log must take it in its insert the same way, or the order below does not hold;
     * AuditPagingTest reads the sources for an insert that does not.
     */
    public static final long APPEND_LOCK = 0x61756469746c6f67L;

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
        // An id is taken at the insert and not at the commit, so two open transactions could commit in the other
        // order, and a reader paging by id would already be past the lower id when it appears.
        // The lock is held until this transaction ends, so the next append takes its id only after this one is
        // visible or gone, and ids become visible in ascending order.
        // It is taken in the insert's own statement, in a materialized CTE the row is selected from, so the id's
        // nextval runs after the lock is held and no caller can insert without it.
        // It is taken last in the callers' transactions, after their own row locks, so it cannot deadlock with them.
        jdbc.sql("""
                WITH ordered AS MATERIALIZED (SELECT pg_advisory_xact_lock(?))
                INSERT INTO audit_log (actor, actor_role, action, tenant_id, target_type, target_id, detail)
                SELECT ?, ?, ?, ?, ?, ?, CAST(? AS jsonb) FROM ordered""")
                .params(APPEND_LOCK, actor.name(), actor.role().name(), action, tenantId, targetType, targetId, body)
                .update();
    }

    /**
     * Entries with an id above {@code afterId}, in id order.
     * A reader that keeps the last id it saw and asks for what follows misses nothing, because {@link #record} makes
     * ids visible in ascending order.
     */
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
