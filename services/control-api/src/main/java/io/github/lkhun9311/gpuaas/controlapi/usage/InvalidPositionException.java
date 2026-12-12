package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;

/** A resume position that lacks its end time or its entry id. */
public class InvalidPositionException extends InvalidRequestException {

    public InvalidPositionException(String message) {
        super(message);
    }
}
