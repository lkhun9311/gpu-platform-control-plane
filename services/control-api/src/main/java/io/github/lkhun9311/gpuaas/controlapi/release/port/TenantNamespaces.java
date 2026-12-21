package io.github.lkhun9311.gpuaas.controlapi.release.port;

import java.util.Optional;
import java.util.Set;

/** The one namespace a tenant serves models in, by the rule the gateway routes that tenant's requests by. */
public interface TenantNamespaces {

    /** One read of the cluster's GPUQuotaPolicies, so every rule one call applies sees the same policies. */
    Policies read();

    /**
     * The tenant the namespace's own tenant label names, or empty when it has none or does not exist.
     * The tenant bundle sets that label on the namespace, which a tenant cannot edit, so it says who owns the namespace
     * where a policy only says where a tenant's requests are routed.
     */
    Optional<String> labelledTenant(String namespace);

    /**
     * Whether the namespace is being deleted: its deletion has begun or the apiserver reports it Terminating.
     * Such a namespace refuses every new Pod, while the objects in it stay readable and writable until they are removed.
     */
    boolean terminating(String namespace);

    /** The policies as one read found them. */
    interface Policies {

        /** The namespace the tenant's oldest policy targets, as the gateway routes it, or empty when it has none. */
        Optional<String> namespaceOf(String tenant);

        /** Every tenant some policy targets the namespace for, oldest policy or not. */
        Set<String> tenantsTargeting(String namespace);
    }
}
