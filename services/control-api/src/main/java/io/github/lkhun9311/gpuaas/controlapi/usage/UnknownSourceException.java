package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;

/** A usage source name no configured gateway carries. */
public class UnknownSourceException extends NotFoundException {
    public UnknownSourceException(String message) {
        super(message);
    }
}
