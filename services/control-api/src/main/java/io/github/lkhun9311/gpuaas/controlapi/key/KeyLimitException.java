package io.github.lkhun9311.gpuaas.controlapi.key;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/**
 * An issue would take the active keys past a bound of {@link KeyLimits}.
 * It is a state the caller can change by revoking a key, not a malformed request.
 */
public class KeyLimitException extends DomainException {
    public KeyLimitException(String message) {
        super(message);
    }
}
