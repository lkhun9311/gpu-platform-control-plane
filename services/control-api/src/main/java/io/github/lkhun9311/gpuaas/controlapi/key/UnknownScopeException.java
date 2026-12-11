package io.github.lkhun9311.gpuaas.controlapi.key;

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;

/** An issue asked for a scope outside {@link ApiKeyService#SCOPES}, or for a null one. */
public class UnknownScopeException extends InvalidRequestException {
    public UnknownScopeException(String message) {
        super(message);
    }
}
