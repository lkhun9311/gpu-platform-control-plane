package io.github.lkhun9311.gpuaas.controlapi.key.persistence;

import io.github.lkhun9311.gpuaas.controlapi.key.ApiKey;
import io.github.lkhun9311.gpuaas.controlapi.key.port.ApiKeyByHash;
import java.sql.Array;
import java.sql.SQLException;
import java.time.OffsetDateTime;
import java.util.Arrays;
import java.util.List;
import java.util.Optional;
import java.util.UUID;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

/**
 * The Postgres side of {@link ApiKeyByHash}.
 * Its row mapping repeats ApiKeyService's until stage 2 moves all key SQL here and one mapping is left.
 */
@Repository
public class JdbcApiKeyByHash implements ApiKeyByHash {

    private final JdbcClient jdbc;

    public JdbcApiKeyByHash(JdbcClient jdbc) {
        this.jdbc = jdbc;
    }

    @Override
    public Optional<ApiKey> find(String keyHash) {
        return jdbc.sql("""
                SELECT id, tenant_id, key_prefix, scopes, version, status, created_at, created_by, revoked_at, revoked_by
                FROM api_keys WHERE key_hash = ?""")
                .param(keyHash)
                .query((rs, i) -> new ApiKey(
                        rs.getObject("id", UUID.class),
                        rs.getString("tenant_id"),
                        rs.getString("key_prefix"),
                        strings(rs.getArray("scopes")),
                        rs.getInt("version"),
                        rs.getString("status"),
                        rs.getObject("created_at", OffsetDateTime.class),
                        rs.getString("created_by"),
                        rs.getObject("revoked_at", OffsetDateTime.class),
                        rs.getString("revoked_by")))
                .optional();
    }

    private static List<String> strings(Array a) throws SQLException {
        return a == null ? List.of() : Arrays.asList((String[]) a.getArray());
    }
}
