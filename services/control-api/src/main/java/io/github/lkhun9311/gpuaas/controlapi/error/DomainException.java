package io.github.lkhun9311.gpuaas.controlapi.error;

/**
 * A refusal decided by a use case, in no front end's vocabulary.
 * REST and gRPC each map it to their own status, so the rule is written once and the codes twice.
 */
public abstract class DomainException extends RuntimeException {
    protected DomainException(String message) {
        super(message);
    }
}
