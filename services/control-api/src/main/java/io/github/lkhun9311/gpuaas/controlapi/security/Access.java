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
 *   <li>viewer: read its own tenant's keys and usage, and change nothing.
 * </ul>
 *
 * <p>A non-admin is bound to one tenant, and a request about any other tenant is refused rather than answered empty,
 * so a caller cannot tell an absent tenant from one it may not see by the shape of the answer.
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

    public boolean canManageKeys(Authentication auth, String tenant) {
        if (!(caller(auth) instanceof Caller c)) {
            return false;
        }
        return c.role() == Role.ADMIN || c.role() == Role.TENANT_ADMIN && tenant != null && tenant.equals(c.tenant());
    }

    private static Object caller(Authentication auth) {
        return auth == null ? null : auth.getPrincipal();
    }
}
