package io.github.lkhun9311.gpuaas.controlapi.key.port;

import io.github.lkhun9311.gpuaas.controlapi.key.ApiKey;
import java.util.List;

/** Lists a tenant's keys, never with their secrets or hashes. */
public interface ListKeysUseCase {

    /** @throws io.github.lkhun9311.gpuaas.controlapi.tenant.TenantNotFoundException for an absent tenant */
    List<ApiKey> list(String tenant);
}
