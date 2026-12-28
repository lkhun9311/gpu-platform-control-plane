package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces;
import java.util.Optional;
import java.util.function.Function;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * Reads something out of the namespace that is a tenant's own, for its people to see.
 *
 * <p>The namespace rule is {@link ModelReleaseService}'s for a read: the one the tenant's oldest policy targets, and only
 * while it carries that tenant's own label.
 *
 * @param found what was read
 * @param terminating whether the namespace is being deleted, and what is in it with it
 */
public record OwnNamespace<T>(T found, boolean terminating) {

    private static final Logger log = LoggerFactory.getLogger(OwnNamespace.class);

    /**
     * @param read is given the namespace's name
     * @throws NoTenantNamespaceException when the tenant has no namespace of its own
     */
    public static <T> OwnNamespace<T> read(TenantNamespaces namespaces, String tenant, Function<String, T> read) {
        String namespace = own(namespaces, tenant).name();
        T found = read.apply(namespace);
        // The namespace may have passed to another tenant while it was read, and then what was found is not this one's.
        Own after = own(namespaces, tenant);
        if (!after.name().equals(namespace)) {
            log.warn("the namespace of tenant {} changed while it was read", tenant);
            throw new NoTenantNamespaceException();
        }
        return new OwnNamespace<>(found, after.terminating());
    }

    private record Own(String name, boolean terminating) {}

    /** Every refusal is the same to the caller, because the difference would say that another tenant holds the namespace. */
    private static Own own(TenantNamespaces namespaces, String tenant) {
        Optional<String> name = namespaces.read().namespaceOf(tenant);
        if (name.isEmpty()) {
            log.warn("tenant {} has no GPUQuotaPolicy that names a namespace", tenant);
            throw new NoTenantNamespaceException();
        }
        Optional<TenantNamespaces.Namespace> ns = namespaces.namespace(name.get());
        if (ns.isEmpty() || !tenant.equals(ns.get().tenant())) {
            log.warn("the policy of tenant {} targets namespace {}, which {}", tenant, name.get(),
                    ns.isEmpty() ? "does not exist" : "does not carry its label");
            throw new NoTenantNamespaceException();
        }
        return new Own(name.get(), ns.get().terminating());
    }
}
