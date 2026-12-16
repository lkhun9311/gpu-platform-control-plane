package io.github.lkhun9311.gpuaas.controlapi.release.port;

import java.util.Optional;
import java.util.Set;

/** The one namespace a tenant serves models in, by the rule the gateway routes that tenant's requests by. */
public interface TenantNamespaces {

    /** One read of the cluster's GPUQuotaPolicies, so every rule one call applies sees the same policies. */
    Policies read();

    /** The policies as one read found them. */
    interface Policies {

        /** The namespace the tenant's oldest policy targets, as the gateway routes it, or empty when it has none. */
        Optional<String> namespaceOf(String tenant);

        /** Every tenant some policy targets the namespace for, oldest policy or not. */
        Set<String> tenantsTargeting(String namespace);
    }
}
