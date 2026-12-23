package io.github.lkhun9311.gpuaas.controlapi.release;

/**
 * The namespace passed to another tenant while the call ran, and nothing was written.
 * To the caller it is a change like any other; it has a type of its own because looking at the object again, as after
 * a conflicting write, would act for a tenant the call did not begin for.
 */
public class NamespaceOwnerChangedException extends ConcurrentReleaseException {
    public NamespaceOwnerChangedException(String message) {
        super(message);
    }
}
