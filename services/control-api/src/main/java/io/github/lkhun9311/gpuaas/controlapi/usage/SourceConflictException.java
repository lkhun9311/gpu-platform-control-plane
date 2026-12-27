package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/** The source cannot be retired as things stand: it is configured, still runs, or was retired before. */
public class SourceConflictException extends DomainException {
    public SourceConflictException(String message) {
        super(message);
    }
}
