package io.github.lkhun9311.gpuaas.controlapi.key.port;

/**
 * Counts the active keys; the outbound port the key bounds arrived with.
 * It is a port, not one more query in ApiKeyService, because ArchitectureTest refuses new JDBC in core code.
 */
public interface ActiveKeys {

    /** How many active keys one tenant holds, and how many all tenants hold together. */
    record Counts(long ofTenant, long ofAll) {}

    /** The counts as the calling transaction sees them. */
    Counts count(String tenant);
}
