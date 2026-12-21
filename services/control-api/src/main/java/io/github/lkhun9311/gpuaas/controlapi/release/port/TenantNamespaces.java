package io.github.lkhun9311.gpuaas.controlapi.release.port;

import java.util.Optional;
import java.util.Set;

/** The one namespace a tenant serves models in, by the rule the gateway routes that tenant's requests by. */
public interface TenantNamespaces {

    /** One read of the cluster's GPUQuotaPolicies, so every rule one call applies sees the same policies. */
    Policies read();

    /**
     * One read of the namespace, or empty when it does not exist.
     * Its owner and its liveness come from the same response, so a check cannot pass on one answer's owner and another
     * answer's liveness.
     */
    Optional<Namespace> namespace(String namespace);

    /**
     * A namespace as one read found it.
     *
     * @param tenant the tenant its own tenant label names, or null when it has none; the tenant bundle sets that label,
     *     which a tenant cannot edit, so it says who owns the namespace where a policy only says where a tenant's
     *     requests are routed
     * @param terminating whether its deletion has begun or the apiserver reports it Terminating; such a namespace
     *     refuses every new Pod, while the objects in it stay readable and writable until they are removed
     */
    record Namespace(String tenant, boolean terminating) {
    }

    /** The policies as one read found them. */
    interface Policies {

        /** The namespace the tenant's oldest policy targets, as the gateway routes it, or empty when it has none. */
        Optional<String> namespaceOf(String tenant);

        /** Every tenant some policy targets the namespace for, oldest policy or not. */
        Set<String> tenantsTargeting(String namespace);
    }
}
