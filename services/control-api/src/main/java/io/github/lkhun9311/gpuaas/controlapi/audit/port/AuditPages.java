package io.github.lkhun9311.gpuaas.controlapi.audit.port;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import java.time.OffsetDateTime;
import java.util.List;

/** Reads the audit log from its newest entry back, from a fixed place that new entries do not move. */
public interface AuditPages {

    /**
     * One entry as it was written, which no tenant may see as it is.
     *
     * @param position its number in the tenant's own log, from 1; it never changes, because the log is append-only and
     *     its ids become visible in ascending order
     * @param detail JSON
     */
    record Row(long position, OffsetDateTime at, String actor, String actorRole, String action, String targetId,
            String detail) {}

    /**
     * A tenant's entries of these actions below a position, newest first.
     * Positions count its other entries too, so a cursor still holds after the list of actions has changed.
     */
    List<Row> ofTenant(String tenant, List<String> actions, long before, int limit);

    /** Every tenant's entries with an id below this one, newest first. */
    List<AuditLog.Entry> ofEveryone(long before, int limit);
}
