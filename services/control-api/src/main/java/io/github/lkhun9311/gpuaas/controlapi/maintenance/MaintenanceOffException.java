package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/** This deployment has not turned node maintenance on, so it has no right on nodes and runs no loop. */
public class MaintenanceOffException extends DomainException {
    public MaintenanceOffException() {
        super("node maintenance is not turned on in this deployment");
    }
}
