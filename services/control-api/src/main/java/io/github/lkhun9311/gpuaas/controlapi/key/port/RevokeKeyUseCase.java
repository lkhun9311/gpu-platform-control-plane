package io.github.lkhun9311.gpuaas.controlapi.key.port;

import io.github.lkhun9311.gpuaas.controlapi.key.ApiKey;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.util.UUID;

/** Revokes a key of a tenant. */
public interface RevokeKeyUseCase {

    /** The answer to a revoke, with the key-set version the gateway must reach for the revoke to be in force. */
    record RevokedKey(ApiKey key, long snapshotVersion) {}

    /** @throws io.github.lkhun9311.gpuaas.controlapi.key.KeyNotFoundException when the tenant holds no such key */
    RevokedKey revoke(Caller actor, String tenant, UUID id);
}
