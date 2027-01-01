package io.github.lkhun9311.gpuaas.controlapi.security;

import io.github.lkhun9311.gpuaas.controlapi.security.Permissions.Resource;
import io.github.lkhun9311.gpuaas.controlapi.security.Permissions.Verb;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.security.core.Authentication;
import org.springframework.stereotype.Component;

/**
 * What each use of this API asks {@link Permissions}, in one place for REST and gRPC alike.
 *
 * <p>With {@link RolePermissions} the answers are:
 *
 * <ul>
 *   <li>admin: everything, including creating tenants, reading the whole audit log, reconciling usage and settling its gaps.
 *   <li>tenant-admin: read its own tenant, and issue and revoke that tenant's keys.
 *   <li>viewer: read its own tenant's keys, usage, deployments, training jobs, queues, quota and part of the audit log, and
 *       change nothing.
 *   <li>tenant-admin and admin also release and roll back models, in the namespace of the tenant they act on.
 *   <li>usage-reader: see below.
 * </ul>
 *
 * <p>A non-admin is bound to one tenant, and a request about any other tenant is refused rather than answered empty,
 * so a caller cannot tell an absent tenant from one it may not see by the shape of the answer.
 *
 * <p>usage-reader: read every tenant's usage totals and records, and nothing else; not even keys, tenants or the audit
 * log.
 * It is bound to no tenant, so the tenant rule above never lets it read a tenant's other data.
 */
@Component("access")
public class Access {

    private static final Logger log = LoggerFactory.getLogger(Access.class);

    private final Permissions permissions;

    public Access(Permissions permissions) {
        this.permissions = permissions;
    }

    public boolean isAdmin(Authentication auth) {
        return isAdmin(caller(auth));
    }

    public boolean isAdmin(Caller caller) {
        return allowed(caller, Verb.UPDATE, Resource.ALL, null);
    }

    /**
     * Whether answers go out as they are kept, with what is the platform's in them.
     *
     * <p>It is the right to read usage of every tenant at once, which an administrator and billing's account have.
     * Everyone else is of one tenant and gets what is about that tenant.
     */
    public boolean readsAsThePlatform(Authentication auth) {
        return readsAsThePlatform(caller(auth));
    }

    public boolean readsAsThePlatform(Caller caller) {
        return allowed(caller, Verb.GET, Resource.USAGE, null);
    }

    public boolean canReadTenant(Authentication auth, String tenant) {
        return allowed(caller(auth), Verb.GET, Resource.TENANTS, tenant);
    }

    /** Every tenant's entries at once, as they were written. */
    public boolean canReadAudit(Authentication auth) {
        return allowed(caller(auth), Verb.GET, Resource.AUDIT, null);
    }

    /** One tenant's part of the log, in what that tenant may see of it. */
    public boolean canReadTenantAudit(Authentication auth, String tenant) {
        return allowed(caller(auth), Verb.GET, Resource.AUDIT, tenant);
    }

    /** It is the right to read a rollout's status, which is what a deployment's state is. */
    public boolean canReadDeployments(Authentication auth, String tenant) {
        return canUseReleases(caller(auth), tenant, false);
    }

    /** A tenant's training jobs, queues and quota, which this API only ever reads. */
    public boolean canReadCompute(Authentication auth, String tenant) {
        return allowed(caller(auth), Verb.GET, Resource.COMPUTE, tenant);
    }

    public boolean canReadUsage(Authentication auth, String tenant) {
        return allowed(caller(auth), Verb.GET, Resource.USAGE, tenant);
    }

    public boolean canReadKeys(Authentication auth, String tenant) {
        return canReadKeys(caller(auth), tenant);
    }

    /** On a caller already resolved, for a use case that decides visibility itself. */
    public boolean canReadKeys(Caller caller, String tenant) {
        return allowed(caller, Verb.GET, Resource.APIKEYS, tenant);
    }

    public boolean canManageKeys(Authentication auth, String tenant) {
        return allowed(caller(auth), Verb.UPDATE, Resource.APIKEYS, tenant);
    }

    /**
     * Whether a person may chat with its tenant's models, which spends the tenant's budget.
     *
     * <p>It is the right to issue the tenant's keys and no right of its own: whoever holds that can already call the
     * gateway as the tenant, so the console's playground gives nobody a power they lacked.
     * A caller bound to no tenant has none to charge, so an administrator may not.
     */
    public boolean canChat(Caller caller) {
        return caller.tenant() != null && allowed(caller, Verb.UPDATE, Resource.APIKEYS, caller.tenant());
    }

    /** @param tenant null asks for the right to release in any namespace, whoever owns it */
    public boolean canUseReleases(Caller caller, String tenant, boolean write) {
        return allowed(caller, write ? Verb.UPDATE : Verb.GET, Resource.RELEASES, tenant);
    }

    private boolean allowed(Caller caller, Verb verb, Resource resource, String tenant) {
        if (caller == null) {
            return false;
        }
        try {
            return permissions.allows(caller, verb, resource, tenant);
        } catch (RuntimeException e) {
            // Without an answer nothing is known in the caller's favour, so it is refused as if the answer were no.
            log.error("no answer to whether a caller may {} {}, so it is refused", verb, resource, e);
            return false;
        }
    }

    private static Caller caller(Authentication auth) {
        return auth != null && auth.getPrincipal() instanceof Caller c ? c : null;
    }
}
