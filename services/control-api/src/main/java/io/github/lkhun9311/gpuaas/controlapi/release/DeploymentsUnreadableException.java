package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/** The apiserver answered and refused this service, so a retry changes nothing until an operator grants the right. */
public class DeploymentsUnreadableException extends DomainException {
    public DeploymentsUnreadableException(Throwable cause) {
        super("the control API may not read this tenant's deployments");
        initCause(cause);
    }
}
