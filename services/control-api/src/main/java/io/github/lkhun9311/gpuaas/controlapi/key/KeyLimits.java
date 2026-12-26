package io.github.lkhun9311.gpuaas.controlapi.key;

import org.springframework.boot.context.properties.ConfigurationProperties;
import org.springframework.boot.context.properties.bind.DefaultValue;

/**
 * How many active keys may exist.
 *
 * <p>Every active key is one entry of the one Secret the gateway reads, and Kubernetes bounds a Secret's size, so an
 * unbounded key set ends in a Secret write that is refused, after which no issue and no revoke reaches the gateway.
 * The bounds are settings, not measurements: an entry is its 71-byte name and a tenant name of at most 63 bytes, so the
 * default total keeps the Secret's data below 1MiB for tenant names of any length.
 * A total above {@link #MOST_ACTIVE} could not be published for such names, so it is refused at the start.
 * Entries an operator added to the Secret by hand are not counted, so an operator who keeps many lowers the total.
 *
 * @param maxActivePerTenant the most active keys one tenant may hold, so that one tenant cannot use up the total
 * @param maxActive the most active keys of all tenants together
 */
@ConfigurationProperties(prefix = "control-api.keys")
public record KeyLimits(@DefaultValue("1000") int maxActivePerTenant, @DefaultValue("7000") int maxActive) {

    /** How many entries of 71 and 63 bytes fit into the 1048576 bytes Kubernetes allows a Secret's data. */
    static final int MOST_ACTIVE = 1_048_576 / (71 + 63);

    public KeyLimits {
        if (maxActivePerTenant < 1 || maxActive < 1) {
            throw new IllegalArgumentException(
                    "control-api.keys.max-active-per-tenant and max-active must be at least 1");
        }
        if (maxActive > MOST_ACTIVE) {
            throw new IllegalArgumentException("control-api.keys.max-active must be at most " + MOST_ACTIVE
                    + ", the entries the gateway's key Secret can hold");
        }
    }
}
