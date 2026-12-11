package io.github.lkhun9311.gpuaas.controlapi.tenant;

import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;

/** No tenant by that id. */
public class TenantNotFoundException extends NotFoundException {
    public TenantNotFoundException(String message) {
        super(message);
    }
}
