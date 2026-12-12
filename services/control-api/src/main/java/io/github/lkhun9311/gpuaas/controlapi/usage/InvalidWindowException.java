package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;

/** A usage window that is empty, inverted or longer than {@link UsageWindow#MAX}. */
public class InvalidWindowException extends InvalidRequestException {
    public InvalidWindowException(String message) {
        super(message);
    }
}
