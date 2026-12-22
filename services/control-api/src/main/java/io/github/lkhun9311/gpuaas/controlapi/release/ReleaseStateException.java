package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/** The deployment exists, but its state does not allow the change now: a rollout still running, or nothing to roll back to. */
public class ReleaseStateException extends DomainException {
    public ReleaseStateException(String message) {
        super(message);
    }
}
