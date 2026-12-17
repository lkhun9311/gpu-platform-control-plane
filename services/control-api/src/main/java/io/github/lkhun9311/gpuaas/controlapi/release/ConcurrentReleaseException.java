package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/**
 * The object changed between the read that decided the write and the write itself.
 * Retrying reads it again, so the precondition and the kept release are decided on what is really there.
 */
public class ConcurrentReleaseException extends DomainException {
    public ConcurrentReleaseException(String message) {
        super(message);
    }
}
