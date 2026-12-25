package io.github.lkhun9311.gpuaas.controlapi.security;

import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import java.util.Collection;
import java.util.List;
import org.springframework.security.core.GrantedAuthority;
import org.springframework.security.core.authority.SimpleGrantedAuthority;
import org.springframework.security.core.userdetails.UserDetails;

/**
 * An authenticated account: its role, and for a non-admin the one tenant it is bound to.
 *
 * @param tenant null for an admin, the bound tenant otherwise
 */
public record Caller(String name, String password, Role role, String tenant) implements UserDetails {

    /**
     * A caller from the configuration, whichever way it proves itself: the one place that ties an identity to a tenant.
     * It refuses a pair that would let a tenant-bound role act on no tenant, or on every one.
     * An admin and a usage-reader act across tenants, so a tenant named for either is refused rather than ignored.
     *
     * @param entry how a refusal names it, because the refusal is logged and a person's subject must not be
     * @param password null for a caller that proves itself with a token
     */
    static Caller bound(String entry, String name, String password, Role role, String tenant) {
        boolean named = tenant != null && !tenant.isBlank();
        boolean acrossTenants = role == Role.ADMIN || role == Role.USAGE_READER;
        if (!acrossTenants && !named) {
            throw new IllegalStateException(entry + " is " + role + " and names no tenant");
        }
        if (acrossTenants && named) {
            throw new IllegalStateException(
                    entry + " is " + role + " and names a tenant; that role reads every tenant");
        }
        return new Caller(name, password, role, named ? tenant : null);
    }

    @Override
    public Collection<? extends GrantedAuthority> getAuthorities() {
        return List.of(new SimpleGrantedAuthority(role.authority()));
    }

    @Override
    public String getPassword() {
        return password;
    }

    @Override
    public String getUsername() {
        return name;
    }

    /** Without the name, because this is what a log line or an exception prints and the name can be a person's subject. */
    @Override
    public String toString() {
        return "Caller[" + role + ", " + tenant + "]";
    }
}
