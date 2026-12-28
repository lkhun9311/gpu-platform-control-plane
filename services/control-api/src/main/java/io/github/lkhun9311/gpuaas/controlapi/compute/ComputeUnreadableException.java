package io.github.lkhun9311.gpuaas.controlapi.compute;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/** The apiserver answered and refused this service, so a retry changes nothing until an operator grants the right. */
public class ComputeUnreadableException extends DomainException {
    public ComputeUnreadableException(Throwable cause) {
        super("the control API may not read this tenant's training jobs, queues or quota");
        initCause(cause);
    }
}
