package io.github.lkhun9311.gpuaas.controlapi.release.port;

import java.util.Optional;

/** The one namespace a tenant serves models in, by the rule the gateway routes that tenant's requests by. */
public interface TenantNamespaces {

    /** Empty when no GPUQuotaPolicy names the tenant, which the gateway also treats as a tenant with no namespace. */
    Optional<String> namespaceOf(String tenant);
}
