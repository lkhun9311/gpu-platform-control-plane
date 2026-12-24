package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/** The Kubernetes API could not be reached or answered with a server error; a caller may retry. */
public class ClusterUnavailableException extends DomainException {
    public ClusterUnavailableException(String message, Throwable cause) {
        super(message);
        initCause(cause);
    }
}
