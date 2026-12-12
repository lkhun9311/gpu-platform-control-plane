package io.github.lkhun9311.gpuaas.controlapi.key;

import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;

/**
 * A key that exists and was revoked, presented as if it were still good.
 * It is not a not-found, because the holder of the secret already knows the key exists and needs a new one, not a
 * second look for a typo.
 */
public class KeyRevokedException extends DomainException {
    public KeyRevokedException(String message) {
        super(message);
    }
}
