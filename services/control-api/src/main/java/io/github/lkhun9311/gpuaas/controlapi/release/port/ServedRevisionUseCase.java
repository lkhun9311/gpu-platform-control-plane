package io.github.lkhun9311.gpuaas.controlapi.release.port;

import io.github.lkhun9311.gpuaas.controlapi.release.RolloutStatus;
import io.github.lkhun9311.gpuaas.controlapi.release.ServedCheck;
import io.github.lkhun9311.gpuaas.controlapi.release.TenantApiKey;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;

/** Decides whether what answers a tenant's requests is the release its deployment names. */
public interface ServedRevisionUseCase {

    /**
     * Compares every serving replica with the release in the spec at the generation of {@code at}.
     * MATCHES is returned only while the object still reads exactly as {@code at} after the replicas answered.
     *
     * @param at the Ready status the caller was just shown, from {@link ModelReleaseUseCase#status}
     * @param tenantApiKey the tenant's gateway key; it is used for this call and kept nowhere
     */
    ServedCheck check(Caller caller, String namespace, String name, RolloutStatus at, TenantApiKey tenantApiKey);
}
