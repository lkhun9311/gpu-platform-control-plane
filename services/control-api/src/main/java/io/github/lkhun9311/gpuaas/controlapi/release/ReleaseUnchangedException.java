package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/**
 * The spec already serves the requested release.
 * Writing it would not change the generation, so no rollout would follow and a caller waiting for one would wait forever.
 */
public class ReleaseUnchangedException extends DomainException {
    public ReleaseUnchangedException(String message) {
        super(message);
    }
}
