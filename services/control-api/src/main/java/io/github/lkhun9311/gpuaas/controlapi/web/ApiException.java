package io.github.lkhun9311.gpuaas.controlapi.web;

import org.springframework.http.HttpStatus;

/** A refusal the API answers with its own status and a reason the caller can act on. */
public class ApiException extends RuntimeException {
    private final HttpStatus status;

    public ApiException(HttpStatus status, String message) {
        super(message);
        this.status = status;
    }

    public HttpStatus status() {
        return status;
    }
}
