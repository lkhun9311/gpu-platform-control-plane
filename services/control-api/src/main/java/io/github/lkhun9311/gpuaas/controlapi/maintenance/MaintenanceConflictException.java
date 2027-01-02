package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/** The request is a good one and what is stored or the node's state refuses it. */
public class MaintenanceConflictException extends DomainException {
    public MaintenanceConflictException(String message) {
        super(message);
    }
}
