package io.github.lkhun9311.gpuaas.controlapi.security;

/**
 * The one question every permission of this API comes down to, whether REST or gRPC asked it.
 *
 * <p>It is phrased as a Kubernetes SubjectAccessReview is, so that #1091 can answer it from the cluster's RBAC by
 * replacing {@link RolePermissions} and nothing that asks.
 * An implementation that gets no answer throws, and {@link Access} then refuses.
 */
public interface Permissions {

    /** The RBAC verb asked for. */
    enum Verb {
        GET,
        UPDATE
    }

    /** The virtual resource asked about; ALL is RBAC's {@code *}, which only a platform administrator holds. */
    enum Resource {
        APIKEYS,
        RELEASES,
        COMPUTE,
        USAGE,
        AUDIT,
        TENANTS,
        ALL
    }

    /** @param tenant null asks about every tenant at once, as a review that names no namespace does */
    boolean allows(Caller caller, Verb verb, Resource resource, String tenant);
}
