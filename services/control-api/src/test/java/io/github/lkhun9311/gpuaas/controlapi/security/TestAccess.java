package io.github.lkhun9311.gpuaas.controlapi.security;

/** The production permissions, for a test that builds by hand a service Spring would have given them to. */
public final class TestAccess {

    private TestAccess() {}

    public static Access byRole() {
        return new Access(new RolePermissions());
    }
}
