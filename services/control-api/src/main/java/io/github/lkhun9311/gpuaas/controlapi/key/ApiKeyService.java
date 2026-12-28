package io.github.lkhun9311.gpuaas.controlapi.key;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.key.port.ActiveKeys;
import io.github.lkhun9311.gpuaas.controlapi.key.port.ApiKeyByHash;
import io.github.lkhun9311.gpuaas.controlapi.key.port.IssueKeyUseCase;
import io.github.lkhun9311.gpuaas.controlapi.key.port.ListKeysUseCase;
import io.github.lkhun9311.gpuaas.controlapi.key.port.ResolveKeyUseCase;
import io.github.lkhun9311.gpuaas.controlapi.key.port.RevokeKeyUseCase;
import io.github.lkhun9311.gpuaas.controlapi.security.Access;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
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
import org.springframework.jdbc.core.RowMapper;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

@Service
/**
 * The key use cases, behind the ports both front ends call.
 * The SQL stays here, beside the rules it enforces, because there is one store and the tests run it for real.
 */
public class ApiKeyService implements IssueKeyUseCase, RevokeKeyUseCase, ListKeysUseCase, ResolveKeyUseCase {

    /**
     * The scopes a key may carry.
     * Only a key carrying inference is published to the gateway, so a scope added here later cannot widen what the
     * gateway accepts without a change to the snapshot query as well.
     */
    public static final Set<String> SCOPES = Set.of("inference");

    /**
     * The one mapping of an api_keys row, used by the key adapter too.
     * It stays here, where the older key SQL is, until stage 2 moves that SQL into the adapter and this with it.
     */
    public static final RowMapper<ApiKey> ROW = (rs, i) -> new ApiKey(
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

    /** The columns {@link #ROW} reads. */
    public static final String COLUMNS =
            "id, tenant_id, key_prefix, scopes, version, status, created_at, created_by, revoked_at, revoked_by";

    private final JdbcClient jdbc;
    private final TenantService tenants;
    private final AuditLog audit;
    private final ApiKeyByHash byHash;
    private final ActiveKeys activeKeys;
    private final KeyLimits limits;
    private final Access access;

    public ApiKeyService(JdbcClient jdbc, TenantService tenants, AuditLog audit, ApiKeyByHash byHash,
            ActiveKeys activeKeys, KeyLimits limits, Access access) {
        this.jdbc = jdbc;
        this.tenants = tenants;
        this.audit = audit;
        this.byHash = byHash;
        this.activeKeys = activeKeys;
        this.limits = limits;
        this.access = access;
    }

    @Override
    @Transactional
    public IssuedKey issue(Caller actor, String tenant, List<String> requested) {
        tenants.require(tenant);
        // JSON lets an array hold null, and the TreeSet below would throw on it as a 500 rather than refuse it.
        // contains(null) is not used because an immutable List.of from an in-process caller throws on it.
        if (requested != null && requested.stream().anyMatch(Objects::isNull)) {
            throw new UnknownScopeException("scopes must not contain null; allowed: " + SCOPES);
        }
        Set<String> scopes = new TreeSet<>(requested == null || requested.isEmpty() ? List.of("inference") : requested);
        if (!SCOPES.containsAll(scopes)) {
            throw new UnknownScopeException("unknown scope in " + scopes + "; allowed: " + SCOPES);
        }
        // The version row is locked first, so two issues cannot both count the last free place.
        long version = bumpSnapshotVersion();
        refuseAboveLimits(actor, tenant);
        String secret = KeyMaterial.mint();
        UUID id = UUID.randomUUID();
        jdbc.sql("""
                INSERT INTO api_keys (id, tenant_id, key_hash, key_prefix, scopes, created_by)
                VALUES (?, ?, ?, ?, ?, ?)""")
                .params(id, tenant, KeyMaterial.hash(secret), KeyMaterial.displayPrefix(secret),
                        scopes.toArray(String[]::new), actor.name())
                .update();
        audit.record(actor, "key.issue", tenant, "api_key", id.toString(),
                Map.of("scopes", List.copyOf(scopes), "snapshotVersion", version));
        return new IssuedKey(require(tenant, id), secret, version);
    }

    /**
     * Revokes a key of the tenant.
     * Revoking a key that is already revoked answers its current state without a second audit entry, so a client
     * retrying a revoke whose answer it lost is not told it failed.
     */
    @Override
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

    @Override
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
                .orElseThrow(() -> new KeyNotFoundException("no key " + id + " in tenant " + tenant));
    }

    /**
     * Visibility is decided before revocation, so another tenant's revoked key is as absent as an unknown one.
     * Only the SHA-256 is compared, as the gateway's Secret does, so the database never sees the secret.
     */
    @Override
    public ApiKey resolve(Caller caller, String secret) {
        ApiKey key = secret == null || secret.isEmpty() ? null : byHash.find(KeyMaterial.hash(secret)).orElse(null);
        if (key == null || !access.canReadKeys(caller, key.tenantId())) {
            throw new KeyNotFoundException("no such key");
        }
        if (!"active".equals(key.status())) {
            throw new KeyRevokedException("key " + key.id() + " is " + key.status());
        }
        return key;
    }

    private long bumpSnapshotVersion() {
        return jdbc.sql("UPDATE key_snapshot_state SET version = version + 1 WHERE id = 1 RETURNING version")
                .query(Long.class)
                .single();
    }

    /**
     * Refuses an issue that would take the active keys past a bound.
     * A refused issue rolls back with its transaction, the version bump included, so it changes nothing.
     */
    private void refuseAboveLimits(Caller actor, String tenant) {
        ActiveKeys.Counts active = activeKeys.count(tenant);
        if (active.ofTenant() >= limits.maxActivePerTenant()) {
            throw new KeyLimitException("tenant " + tenant + " already has " + active.ofTenant() + " active keys, the"
                    + " most one tenant may hold (control-api.keys.max-active-per-tenant); revoke one first");
        }
        if (active.ofAll() >= limits.maxActive()) {
            if (!access.readsAsThePlatform(actor)) {
                // The total is every tenant's together, so a tenant's caller gets only what it can do about it.
                throw new KeyLimitException("the platform can hold no more active keys now; revoke one or ask an administrator");
            }
            throw new KeyLimitException("there are already " + active.ofAll() + " active keys, the most the gateway's"
                    + " key Secret is sized for (control-api.keys.max-active); revoke one first");
        }
    }

    private long snapshotVersion() {
        return jdbc.sql("SELECT version FROM key_snapshot_state WHERE id = 1").query(Long.class).single();
    }

    private static List<String> strings(Array a) throws SQLException {
        return a == null ? List.of() : Arrays.asList((String[]) a.getArray());
    }
}
