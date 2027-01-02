package io.github.lkhun9311.gpuaas.controlapi.maintenance.persistence;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.Maintenance;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.Phase;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.time.Duration;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.UUID;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;
import org.springframework.transaction.annotation.Transactional;

/** Maintenances in Postgres, where every transition is conditional on the version that was read. */
@Repository
public class JdbcMaintenanceStore implements MaintenanceStore {

    private static final String COLUMNS = """
            id, node_name, node_uid, expected_gpus, gpus_given, reason, phase, blocked_by, checks_since, version,
            requested_by, requested_at, phase_at""";

    private static final String OPEN = "phase NOT IN ('RETURNED', 'CANCELLED', 'ABANDONED')";

    /** The bytes of "nodesout" as a number; only {@link #admit} takes it. */
    private static final long ADMIT_LOCK = 0x6e6f6465736f7574L;

    private final JdbcClient jdbc;
    private final AuditLog audit;

    public JdbcMaintenanceStore(JdbcClient jdbc, AuditLog audit) {
        this.jdbc = jdbc;
        this.audit = audit;
    }

    @Override
    public Optional<Maintenance> byKey(String key) {
        return jdbc.sql("SELECT " + COLUMNS + " FROM node_maintenances WHERE idempotency_key = ?").param(key)
                .query(Maintenance.class).optional();
    }

    @Override
    public Optional<Maintenance> find(UUID id) {
        return jdbc.sql("SELECT " + COLUMNS + " FROM node_maintenances WHERE id = ?").param(id)
                .query(Maintenance.class).optional();
    }

    @Override
    public List<Step> steps(UUID id) {
        return jdbc.sql("SELECT at, phase, note FROM node_maintenance_steps WHERE maintenance_id = ? ORDER BY id").param(id)
                .query(Step.class).list();
    }

    @Override
    public List<Maintenance> newest(int limit) {
        return jdbc.sql("SELECT " + COLUMNS + " FROM node_maintenances ORDER BY requested_at DESC, id LIMIT ?").param(limit)
                .query(Maintenance.class).list();
    }

    @Override
    public List<Maintenance> open() {
        return jdbc.sql("SELECT " + COLUMNS + " FROM node_maintenances WHERE " + OPEN + " ORDER BY requested_at, id")
                .query(Maintenance.class).list();
    }

    @Override
    @Transactional
    public Optional<Maintenance> add(Caller actor, Request r, String nodeUid, long gpus) {
        UUID id = UUID.randomUUID();
        int added = jdbc.sql("""
                INSERT INTO node_maintenances
                    (id, idempotency_key, node_name, node_uid, expected_gpus, gpus_given, reason, phase, requested_by)
                VALUES (?, ?, ?, ?, ?, ?, ?, 'REQUESTED', ?)
                ON CONFLICT DO NOTHING""")
                .params(id, r.key(), r.node(), nodeUid, gpus, r.gpus() != null, r.reason(), actor.name())
                .update();
        if (added == 0) {
            return Optional.empty();
        }
        step(id, Phase.REQUESTED, "");
        audit.record(actor, "node_maintenance.request", null, "node", r.node(),
                Map.of("maintenance", id.toString(), "reason", r.reason(), "expectedGpus", gpus));
        return find(id);
    }

    @Override
    @Transactional
    public void admit(int limit) {
        // A statement of its own, so that the count after it sees what the one before it in line committed.
        jdbc.sql("SELECT pg_advisory_xact_lock(?)").param(ADMIT_LOCK).query().listOfRows();
        long out = jdbc.sql("SELECT count(*) FROM node_maintenances WHERE phase <> 'REQUESTED' AND " + OPEN)
                .query(Long.class).single();
        if (out >= limit) {
            return;
        }
        List<Maintenance> next = jdbc.sql("SELECT " + COLUMNS
                + " FROM node_maintenances WHERE phase = 'REQUESTED' ORDER BY requested_at, id LIMIT ?")
                .param(limit - out).query(Maintenance.class).list();
        next.forEach(m -> moved(m, Phase.BLOCKING, ""));
    }

    @Override
    @Transactional
    public boolean move(Maintenance from, Phase to, String note) {
        return moved(from, to, note);
    }

    @Override
    @Transactional
    public boolean moveFor(Caller actor, String action, Maintenance from, Phase to) {
        if (!moved(from, to, "")) {
            return false;
        }
        audit.record(actor, action, null, "node", from.nodeName(),
                Map.of("maintenance", from.id().toString(), "from", from.phase().name()));
        return true;
    }

    private boolean moved(Maintenance from, Phase to, String note) {
        int rows = jdbc.sql("""
                UPDATE node_maintenances SET phase = :to, blocked_by = '', version = version + 1, phase_at = now(),
                    checks_since = CASE WHEN :to IN ('RETURNING', 'RETURNED') THEN checks_since END,
                    checks_at = NULL
                WHERE id = :id AND version = :version""")
                .param("to", to.name()).param("id", from.id()).param("version", from.version()).update();
        if (rows == 1) {
            step(from.id(), to, note);
        }
        return rows == 1;
    }

    private void step(UUID id, Phase phase, String note) {
        jdbc.sql("INSERT INTO node_maintenance_steps (maintenance_id, phase, note) VALUES (?, ?, ?)")
                .params(id, phase.name(), note).update();
    }

    @Override
    public void blocked(Maintenance m, String by) {
        jdbc.sql("UPDATE node_maintenances SET blocked_by = ? WHERE id = ? AND version = ? AND blocked_by <> ?")
                .params(by, m.id(), m.version(), by).update();
    }

    @Override
    public boolean checked(Maintenance m, boolean hold, String failed, Duration settle) {
        // checks_at is read as it was before this statement, so it is the look before this one.
        // What ends a time that held, a failure or a gap, takes a new version, so a replica that saw the time reached just before
        // cannot return the node any more.
        return jdbc.sql("""
                UPDATE node_maintenances SET blocked_by = :failed, checks_at = now(),
                    version = version + CASE WHEN checks_since IS NOT NULL
                        AND (NOT :hold OR checks_at < now() - :settle * interval '1 millisecond' / 2) THEN 1 ELSE 0 END,
                    checks_since = CASE
                        WHEN NOT :hold THEN NULL
                        WHEN checks_at >= now() - :settle * interval '1 millisecond' / 2 THEN coalesce(checks_since, now())
                        ELSE now() END
                WHERE id = :id AND version = :version
                RETURNING coalesce(checks_since <= now() - :settle * interval '1 millisecond', false)""")
                .param("failed", failed).param("hold", hold).param("settle", settle.toMillis())
                .param("id", m.id()).param("version", m.version())
                .query(Boolean.class).optional().orElse(false);
    }

    @Override
    public Set<UUID> closed(Set<UUID> ids) {
        return new HashSet<>(jdbc.sql("SELECT id FROM node_maintenances WHERE id IN (:ids) AND NOT (" + OPEN + ")")
                .param("ids", ids).query(UUID.class).list());
    }
}
