package io.github.lkhun9311.gpuaas.controlapi.release;

/**
 * The apiserver refused the update for a reason that is no answer to the caller, such as a right this service lacks.
 * It is not a DomainException, so the caller still gets a fault; what it adds is that nothing was written for certain.
 */
public class UpdateRefusedException extends RuntimeException {
    public UpdateRefusedException(Throwable cause) {
        super(cause);
    }
}
