package io.github.lkhun9311.gpuaas.controlapi.key.persistence;

import io.github.lkhun9311.gpuaas.controlapi.key.ApiKey;
import io.github.lkhun9311.gpuaas.controlapi.key.ApiKeyService;
import io.github.lkhun9311.gpuaas.controlapi.key.port.ApiKeyByHash;
import java.util.Optional;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

/**
 * The Postgres side of {@link ApiKeyByHash}.
 * It reads with ApiKeyService's row mapping rather than a copy, so a column added to api_keys cannot reach one read
 * and not the other.
 */
@Repository
public class JdbcApiKeyByHash implements ApiKeyByHash {

    private final JdbcClient jdbc;

    public JdbcApiKeyByHash(JdbcClient jdbc) {
        this.jdbc = jdbc;
    }

    @Override
    public Optional<ApiKey> find(String keyHash) {
        return jdbc.sql("SELECT " + ApiKeyService.COLUMNS + " FROM api_keys WHERE key_hash = ?")
                .param(keyHash)
                .query(ApiKeyService.ROW)
                .optional();
    }
}
