package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/**
 * The caller may not act on the named namespace, or may not write releases at all.
 * It is raised before the object is read, so a refusal says nothing about whether the deployment exists.
 */
public class ReleaseDeniedException extends DomainException {
    public ReleaseDeniedException() {
        super("not permitted for this caller");
    }
}
