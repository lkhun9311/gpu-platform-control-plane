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

    @Override
    public String toString() {
        return "Caller[" + name + ", " + role + ", " + tenant + "]";
    }
}
