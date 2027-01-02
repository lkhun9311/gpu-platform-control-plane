package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/** The apiserver answered and refused this service, so a retry changes nothing until an operator grants the right. */
public class NodesUnreadableException extends DomainException {
    public NodesUnreadableException(Throwable cause) {
        super("the control API may not read or change nodes in this cluster");
        initCause(cause);
    }
}
