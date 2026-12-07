package io.github.lkhun9311.gpuaas.controlapi.key;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import io.github.lkhun9311.gpuaas.controlapi.web.ApiException;
import java.sql.Array;
import java.sql.SQLException;
import java.time.OffsetDateTime;
import java.util.Arrays;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Set;
import java.util.TreeSet;
import java.util.UUID;
import org.springframework.http.HttpStatus;
import org.springframework.jdbc.core.RowMapper;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

@Service
public class ApiKeyService {

    /**
     * The scopes a key may carry.
     * Only a key carrying inference is published to the gateway, so a scope added here later cannot widen what the
     * gateway accepts without a change to the snapshot query as well.
     */
    public static final Set<String> SCOPES = Set.of("inference");

    /** A key as listings show it; the secret is never in it. */
    public record ApiKey(
            UUID id,
            String tenantId,
            String keyPrefix,
            List<String> scopes,
            int version,
            String status,
            OffsetDateTime createdAt,
            String createdBy,
            OffsetDateTime revokedAt,
            String revokedBy) {}

    /** The answer to an issue: the only time the secret leaves this service. */
    public record IssuedKey(ApiKey key, String secret, long snapshotVersion) {}

    /** The answer to a revoke, with the key-set version the gateway must reach for the revoke to be in force. */
    public record RevokedKey(ApiKey key, long snapshotVersion) {}

    private static final RowMapper<ApiKey> ROW = (rs, i) -> new ApiKey(
            rs.getObject("id", UUID.class),
            rs.getString("tenant_id"),
            rs.getString("key_prefix"),
            strings(rs.getArray("scopes")),
            rs.getInt("version"),
            rs.getString("status"),
            rs.getObject("created_at", OffsetDateTime.class),
            rs.getString("created_by"),
            rs.getObject("revoked_at", OffsetDateTime.class),
            rs.getString("revoked_by"));

    private static final String COLUMNS =
            "id, tenant_id, key_prefix, scopes, version, status, created_at, created_by, revoked_at, revoked_by";

    private final JdbcClient jdbc;
    private final TenantService tenants;
    private final AuditLog audit;

    public ApiKeyService(JdbcClient jdbc, TenantService tenants, AuditLog audit) {
        this.jdbc = jdbc;
        this.tenants = tenants;
        this.audit = audit;
    }

    @Transactional
    public IssuedKey issue(Caller actor, String tenant, List<String> requested) {
        tenants.require(tenant);
        // JSON lets an array hold null, and the TreeSet below would throw on it as a 500 rather than refuse it.
        // contains(null) is not used because an immutable List.of from an in-process caller throws on it.
        if (requested != null && requested.stream().anyMatch(Objects::isNull)) {
            throw new ApiException(HttpStatus.BAD_REQUEST, "scopes must not contain null; allowed: " + SCOPES);
        }
        Set<String> scopes = new TreeSet<>(requested == null || requested.isEmpty() ? List.of("inference") : requested);
        if (!SCOPES.containsAll(scopes)) {
            throw new ApiException(HttpStatus.BAD_REQUEST, "unknown scope in " + scopes + "; allowed: " + SCOPES);
        }
        String secret = KeyMaterial.mint();
        UUID id = UUID.randomUUID();
        jdbc.sql("""
                INSERT INTO api_keys (id, tenant_id, key_hash, key_prefix, scopes, created_by)
                VALUES (?, ?, ?, ?, ?, ?)""")
                .params(id, tenant, KeyMaterial.hash(secret), KeyMaterial.displayPrefix(secret),
                        scopes.toArray(String[]::new), actor.name())
                .update();
        long version = bumpSnapshotVersion();
        audit.record(actor, "key.issue", tenant, "api_key", id.toString(),
                Map.of("scopes", List.copyOf(scopes), "snapshotVersion", version));
        return new IssuedKey(require(tenant, id), secret, version);
    }

    /**
     * Revokes a key of the tenant.
     * Revoking a key that is already revoked answers its current state without a second audit entry, so a client
     * retrying a revoke whose answer it lost is not told it failed.
     */
    @Transactional
    public RevokedKey revoke(Caller actor, String tenant, UUID id) {
        int changed = jdbc.sql("""
                UPDATE api_keys SET status = 'revoked', version = version + 1, revoked_at = now(), revoked_by = ?
                WHERE id = ? AND tenant_id = ? AND status = 'active'""")
                .params(actor.name(), id, tenant)
                .update();
        if (changed == 0) {
            ApiKey current = require(tenant, id);
            return new RevokedKey(current, snapshotVersion());
        }
        long version = bumpSnapshotVersion();
        audit.record(actor, "key.revoke", tenant, "api_key", id.toString(), Map.of("snapshotVersion", version));
        return new RevokedKey(require(tenant, id), version);
    }

    public List<ApiKey> list(String tenant) {
        tenants.require(tenant);
        return jdbc.sql("SELECT " + COLUMNS + " FROM api_keys WHERE tenant_id = ? ORDER BY created_at, id")
                .param(tenant)
                .query(ROW)
                .list();
    }

    /** Looks the key up within the tenant, so a key id from another tenant is as absent as one that never existed. */
    public ApiKey require(String tenant, UUID id) {
        return jdbc.sql("SELECT " + COLUMNS + " FROM api_keys WHERE id = ? AND tenant_id = ?")
                .params(id, tenant)
                .query(ROW)
                .optional()
                .orElseThrow(() -> new ApiException(HttpStatus.NOT_FOUND, "no key " + id + " in tenant " + tenant));
    }

    private long bumpSnapshotVersion() {
        return jdbc.sql("UPDATE key_snapshot_state SET version = version + 1 WHERE id = 1 RETURNING version")
                .query(Long.class)
                .single();
    }

    private long snapshotVersion() {
        return jdbc.sql("SELECT version FROM key_snapshot_state WHERE id = 1").query(Long.class).single();
    }

    private static List<String> strings(Array a) throws SQLException {
        return a == null ? List.of() : Arrays.asList((String[]) a.getArray());
    }
}
