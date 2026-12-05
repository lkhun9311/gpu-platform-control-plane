package io.github.lkhun9311.gpuaas.controlapi.tenant;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.web.ApiException;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import org.springframework.dao.DuplicateKeyException;
import org.springframework.http.HttpStatus;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

@Service
public class TenantService {

    public record Tenant(String id, String displayName, OffsetDateTime createdAt, String createdBy) {}

    private final JdbcClient jdbc;
    private final AuditLog audit;

    public TenantService(JdbcClient jdbc, AuditLog audit) {
        this.jdbc = jdbc;
        this.audit = audit;
    }

    @Transactional
    public Tenant create(Caller actor, String id, String displayName) {
        try {
            jdbc.sql("INSERT INTO tenants (id, display_name, created_by) VALUES (?, ?, ?)")
                    .params(id, displayName, actor.name())
                    .update();
        } catch (DuplicateKeyException e) {
            throw new ApiException(HttpStatus.CONFLICT, "tenant " + id + " already exists");
        }
        audit.record(actor, "tenant.create", id, "tenant", id, Map.of("displayName", displayName));
        return find(id).orElseThrow();
    }

    public Optional<Tenant> find(String id) {
        return jdbc.sql("SELECT id, display_name, created_at, created_by FROM tenants WHERE id = ?")
                .param(id)
                .query(Tenant.class)
                .optional();
    }

    public Tenant require(String id) {
        return find(id).orElseThrow(() -> new ApiException(HttpStatus.NOT_FOUND, "no tenant " + id));
    }

    public List<Tenant> list() {
        return jdbc.sql("SELECT id, display_name, created_at, created_by FROM tenants ORDER BY id")
                .query(Tenant.class)
                .list();
    }
}
