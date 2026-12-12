package io.github.lkhun9311.gpuaas.controlapi.config;

/** The roles; what each may do is decided in {@code security.Access}. */
public enum Role {
    ADMIN,
    TENANT_ADMIN,
    VIEWER,
    /**
     * Reads usage totals and records of every tenant, and nothing else.
     * It exists for billing, which rates every tenant and would otherwise need an admin account that can also issue
     * and revoke keys and create tenants.
     */
    USAGE_READER;

    public String authority() {
        return "ROLE_" + name();
    }
}
