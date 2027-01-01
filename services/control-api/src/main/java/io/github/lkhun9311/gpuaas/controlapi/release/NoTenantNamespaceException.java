package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;

/** The tenant has no namespace of its own to serve in; it says nothing of whose the one its policy names is. */
public class NoTenantNamespaceException extends NotFoundException {
    public NoTenantNamespaceException() {
        super("no namespace is set up for this tenant");
    }
}
