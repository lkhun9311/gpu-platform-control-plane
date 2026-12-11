package io.github.lkhun9311.gpuaas.controlapi.error;

/** The request is refused for what it asks, whoever asks it and whatever is stored. */
public class InvalidRequestException extends DomainException {
    public InvalidRequestException(String message) {
        super(message);
    }
}
