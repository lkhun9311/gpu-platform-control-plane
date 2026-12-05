package io.github.lkhun9311.gpuaas.controlapi.config;

/** The three roles; what each may do is decided in {@code security.Access}. */
public enum Role {
    ADMIN,
    TENANT_ADMIN,
    VIEWER;

    public String authority() {
        return "ROLE_" + name();
    }
}
