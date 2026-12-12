package io.github.lkhun9311.gpuaas.controlapi.key.port;

import io.github.lkhun9311.gpuaas.controlapi.key.ApiKey;
import java.util.Optional;

/**
 * Finds a key by the SHA-256 of its secret; the outbound port the resolve use case arrived with.
 * It is a port, not one more query in ApiKeyService, because ArchitectureTest refuses new JDBC in core code and only
 * the existing calls are frozen.
 */
public interface ApiKeyByHash {

    /** The key of any tenant and any status, or empty. */
    Optional<ApiKey> find(String keyHash);
}
