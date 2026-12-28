package io.github.lkhun9311.gpuaas.controlapi.security;

import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import org.springframework.stereotype.Component;

/**
 * Answers from the role and tenant the configuration binds a caller to.
 *
 * <p>It is the only code that reads a caller's role, which is what lets #1091 replace it as a whole.
 */
@Component
class RolePermissions implements Permissions {

    @Override
    public boolean allows(Caller caller, Verb verb, Resource resource, String tenant) {
        return switch (caller.role()) {
            case ADMIN -> true;
            case USAGE_READER -> verb == Verb.GET && resource == Resource.USAGE;
            case TENANT_ADMIN, VIEWER -> tenant != null && tenant.equals(caller.tenant()) && inItsTenant(caller.role(), verb, resource);
        };
    }

    private static boolean inItsTenant(Role role, Verb verb, Resource resource) {
        return switch (resource) {
            case APIKEYS, RELEASES -> verb == Verb.GET || role == Role.TENANT_ADMIN;
            case COMPUTE, USAGE, TENANTS, AUDIT -> verb == Verb.GET;
            case ALL -> false;
        };
    }
}
