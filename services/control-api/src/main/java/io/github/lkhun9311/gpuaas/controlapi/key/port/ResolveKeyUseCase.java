package io.github.lkhun9311.gpuaas.controlapi.key.port;

import io.github.lkhun9311.gpuaas.controlapi.key.ApiKey;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;

/**
 * Answers whose key a secret is, for a control-path caller that checks a key once.
 * It reads Postgres, so it must not sit on the per-request inference path, which reads the gateway's Secret instead.
 */
public interface ResolveKeyUseCase {

    /**
     * @throws io.github.lkhun9311.gpuaas.controlapi.key.KeyNotFoundException for an unknown key, and for a key of a
     *     tenant the caller may not read, so a tenant-bound caller learns nothing about another tenant's keys
     * @throws io.github.lkhun9311.gpuaas.controlapi.key.KeyRevokedException for a revoked key the caller may read
     */
    ApiKey resolve(Caller caller, String secret);
}
