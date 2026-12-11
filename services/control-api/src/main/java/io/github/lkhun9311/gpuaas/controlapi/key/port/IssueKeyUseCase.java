package io.github.lkhun9311.gpuaas.controlapi.key.port;

import io.github.lkhun9311.gpuaas.controlapi.key.ApiKey;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.util.List;

/** Issues a key to a tenant; only REST offers it, because the answer carries a secret once. */
public interface IssueKeyUseCase {

    /** The answer to an issue: the only time the secret leaves this service. */
    record IssuedKey(ApiKey key, String secret, long snapshotVersion) {}

    /**
     * @param scopes null or empty for the default scope
     * @throws io.github.lkhun9311.gpuaas.controlapi.key.UnknownScopeException for a scope this service does not issue
     * @throws io.github.lkhun9311.gpuaas.controlapi.tenant.TenantNotFoundException for an absent tenant
     */
    IssuedKey issue(Caller actor, String tenant, List<String> scopes);
}
