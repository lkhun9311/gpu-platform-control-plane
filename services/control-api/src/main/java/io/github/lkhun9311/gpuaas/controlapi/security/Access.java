package io.github.lkhun9311.gpuaas.controlapi.security;

import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import org.springframework.security.core.Authentication;
import org.springframework.stereotype.Component;

/**
 * Who may do what, in one place so the permission tests have one thing to pin.
 *
 * <ul>
 *   <li>admin: everything, including creating tenants, reading the audit log and reconciling usage.
 *   <li>tenant-admin: read its own tenant, and issue and revoke that tenant's keys.
 *   <li>viewer: read its own tenant's keys, usage and rollout status, and change nothing.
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

    public boolean isAdmin(Authentication auth) {
        return caller(auth) instanceof Caller c && c.role() == Role.ADMIN;
    }

    public boolean canRead(Authentication auth, String tenant) {
        return caller(auth) instanceof Caller c && mayRead(c, tenant);
    }

    /** The read rule on a caller already resolved, for a use case that decides visibility itself. */
    public static boolean mayRead(Caller c, String tenant) {
        return c != null && (c.role() == Role.ADMIN || tenant != null && tenant.equals(c.tenant()));
    }

    /** The usage read: what {@link #canRead} allows, and any tenant's usage for a usage-reader. */
    public boolean canReadUsage(Authentication auth, String tenant) {
        return caller(auth) instanceof Caller c && (mayRead(c, tenant) || c.role() == Role.USAGE_READER);
    }

    public boolean canManageKeys(Authentication auth, String tenant) {
        if (!(caller(auth) instanceof Caller c)) {
            return false;
        }
        return c.role() == Role.ADMIN || c.role() == Role.TENANT_ADMIN && tenant != null && tenant.equals(c.tenant());
    }

    /**
     * The release rule: an admin, or a tenant-admin of the tenant.
     * It is the key-management rule, because a release changes what a tenant serves as a key changes who it serves.
     */
    public static boolean mayManageReleases(Caller c, String tenant) {
        return c != null
                && (c.role() == Role.ADMIN || c.role() == Role.TENANT_ADMIN && tenant != null && tenant.equals(c.tenant()));
    }

    private static Object caller(Authentication auth) {
        return auth == null ? null : auth.getPrincipal();
    }
}
