package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;

/** A usage window that is empty, inverted, longer than {@link UsageWindow#MAX} or finer than a microsecond. */
public class InvalidWindowException extends InvalidRequestException {
    public InvalidWindowException(String message) {
        super(message);
    }
}
