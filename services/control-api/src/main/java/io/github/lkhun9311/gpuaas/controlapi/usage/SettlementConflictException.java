package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/** The decision cannot be made as things stand: the gap has no end yet, or it was decided before. */
public class SettlementConflictException extends DomainException {
    public SettlementConflictException(String message) {
        super(message);
    }
}
