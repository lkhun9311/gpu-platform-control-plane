package io.github.lkhun9311.gpuaas.controlapi.web;

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;
import io.github.lkhun9311.gpuaas.controlapi.key.KeyLimitException;
import io.github.lkhun9311.gpuaas.controlapi.key.KeyRevokedException;
import io.github.lkhun9311.gpuaas.controlapi.usage.SettlementConflictException;
import io.github.lkhun9311.gpuaas.controlapi.usage.SourceConflictException;
import org.springframework.http.HttpStatus;
import org.springframework.http.ProblemDetail;
import org.springframework.security.access.AccessDeniedException;
import org.springframework.security.authorization.AuthorizationDeniedException;
import org.springframework.web.bind.annotation.ExceptionHandler;
import org.springframework.web.bind.annotation.RestControllerAdvice;
import org.springframework.web.servlet.mvc.method.annotation.ResponseEntityExceptionHandler;

/** Answers refusals as RFC 9457 problem details. */
@RestControllerAdvice
public class ErrorHandling extends ResponseEntityExceptionHandler {

    /** Kept to the statuses and bodies these refusals had as ApiException, so no REST client sees a change. */
    @ExceptionHandler(NotFoundException.class)
    ProblemDetail notFound(NotFoundException e) {
        return ProblemDetail.forStatusAndDetail(HttpStatus.NOT_FOUND, e.getMessage());
    }

    @ExceptionHandler(InvalidRequestException.class)
    ProblemDetail invalid(InvalidRequestException e) {
        return ProblemDetail.forStatusAndDetail(HttpStatus.BAD_REQUEST, e.getMessage());
    }

    /** No REST route raises it today; a revoked key is a state conflict, not a missing resource. */
    @ExceptionHandler(KeyRevokedException.class)
    ProblemDetail revoked(KeyRevokedException e) {
        return ProblemDetail.forStatusAndDetail(HttpStatus.CONFLICT, e.getMessage());
    }

    /** The key set is full for now; revoking a key makes room, so it is a conflict with the current state. */
    @ExceptionHandler(KeyLimitException.class)
    ProblemDetail keyLimit(KeyLimitException e) {
        return ProblemDetail.forStatusAndDetail(HttpStatus.CONFLICT, e.getMessage());
    }

    @ExceptionHandler(SettlementConflictException.class)
    ProblemDetail settlement(SettlementConflictException e) {
        return ProblemDetail.forStatusAndDetail(HttpStatus.CONFLICT, e.getMessage());
    }

    @ExceptionHandler(SourceConflictException.class)
    ProblemDetail source(SourceConflictException e) {
        return ProblemDetail.forStatusAndDetail(HttpStatus.CONFLICT, e.getMessage());
    }

    @ExceptionHandler(ApiException.class)
    ProblemDetail api(ApiException e) {
        return ProblemDetail.forStatusAndDetail(e.status(), e.getMessage());
    }

    /**
     * Method security throws inside the controller, where this advice would otherwise turn it into a 500.
     */
    @ExceptionHandler({AccessDeniedException.class, AuthorizationDeniedException.class})
    ProblemDetail denied(RuntimeException e) {
        return ProblemDetail.forStatusAndDetail(HttpStatus.FORBIDDEN, "not permitted for this caller");
    }

    @ExceptionHandler(IllegalArgumentException.class)
    ProblemDetail badRequest(IllegalArgumentException e) {
        return ProblemDetail.forStatusAndDetail(HttpStatus.BAD_REQUEST, e.getMessage());
    }
}
