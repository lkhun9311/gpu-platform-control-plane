package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import java.time.Duration;
import org.springframework.boot.context.properties.ConfigurationProperties;

/**
 * Settings of node maintenance; none of them is a measurement.
 *
 * @param enabled false refuses every request and runs no loop
 * @param maxNodesOut how many nodes this service keeps out at once
 * @param interval how often the loop looks at the open maintenances
 * @param settle how long every check has to hold before a node is given back
 */
@ConfigurationProperties(prefix = "control-api.node-maintenance")
public record MaintenanceProperties(boolean enabled, int maxNodesOut, Duration interval, Duration settle) {

    public MaintenanceProperties {
        if (maxNodesOut < 1) {
            throw new IllegalArgumentException("control-api.node-maintenance.max-nodes-out is " + maxNodesOut + "; it has to be 1 or more");
        }
        if (interval == null || interval.toMillis() < 1 || settle == null) {
            throw new IllegalArgumentException("control-api.node-maintenance needs an interval and a settle time");
        }
        // The time the checks held starts again after a pause of half the settle time, so slower looks would never end it.
        if (settle.compareTo(interval.multipliedBy(4)) < 0) {
            throw new IllegalArgumentException(
                    "control-api.node-maintenance.settle is " + settle + "; it has to be four times the interval " + interval + " or more");
        }
    }
}
