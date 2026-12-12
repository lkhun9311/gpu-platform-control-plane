package io.github.lkhun9311.gpuaas.controlapi.key;

import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;

/** No such key, or a key of a tenant the caller may not see, which is answered the same way. */
public class KeyNotFoundException extends NotFoundException {
    public KeyNotFoundException(String message) {
        super(message);
    }
}
