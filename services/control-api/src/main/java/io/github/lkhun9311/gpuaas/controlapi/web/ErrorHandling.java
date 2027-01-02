package io.github.lkhun9311.gpuaas.controlapi.web;

import io.github.lkhun9311.gpuaas.controlapi.compute.ComputeUnreadableException;
import io.github.lkhun9311.gpuaas.controlapi.error.DomainException;
import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;
import io.github.lkhun9311.gpuaas.controlapi.key.KeyLimitException;
import io.github.lkhun9311.gpuaas.controlapi.key.KeyRevokedException;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.MaintenanceConflictException;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.MaintenanceOffException;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.NodesUnreadableException;
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException;
import io.github.lkhun9311.gpuaas.controlapi.release.DeploymentsUnreadableException;
import io.github.lkhun9311.gpuaas.controlapi.release.NoTenantNamespaceException;
import io.github.lkhun9311.gpuaas.controlapi.usage.SettlementConflictException;
import io.github.lkhun9311.gpuaas.controlapi.usage.SourceConflictException;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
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

    private static final Logger log = LoggerFactory.getLogger(ErrorHandling.class);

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

    /**
     * The code tells an outage of the cluster from one of this service, which the status alone cannot.
     * The cause goes to the log only, because it names the apiserver's address.
     */
    @ExceptionHandler(ClusterUnavailableException.class)
    ProblemDetail clusterUnavailable(ClusterUnavailableException e) {
        return coded(HttpStatus.SERVICE_UNAVAILABLE, e, "cluster_unreachable");
    }

    @ExceptionHandler(DeploymentsUnreadableException.class)
    ProblemDetail deploymentsUnreadable(DeploymentsUnreadableException e) {
        return coded(HttpStatus.SERVICE_UNAVAILABLE, e, "deployments_unreadable");
    }

    @ExceptionHandler(ComputeUnreadableException.class)
    ProblemDetail computeUnreadable(ComputeUnreadableException e) {
        return coded(HttpStatus.SERVICE_UNAVAILABLE, e, "compute_unreadable");
    }

    @ExceptionHandler(NodesUnreadableException.class)
    ProblemDetail nodesUnreadable(NodesUnreadableException e) {
        return coded(HttpStatus.SERVICE_UNAVAILABLE, e, "nodes_unreadable");
    }

    @ExceptionHandler(MaintenanceOffException.class)
    ProblemDetail maintenanceOff(MaintenanceOffException e) {
        return coded(HttpStatus.SERVICE_UNAVAILABLE, e, "node_maintenance_off");
    }

    @ExceptionHandler(MaintenanceConflictException.class)
    ProblemDetail maintenance(MaintenanceConflictException e) {
        return ProblemDetail.forStatusAndDetail(HttpStatus.CONFLICT, e.getMessage());
    }

    @ExceptionHandler(NoTenantNamespaceException.class)
    ProblemDetail noTenantNamespace(NoTenantNamespaceException e) {
        return coded(HttpStatus.NOT_FOUND, e, "no_namespace");
    }

    private static ProblemDetail coded(HttpStatus status, DomainException e, String code) {
        if (e.getCause() != null) {
            log.warn("{}: {}", e.getMessage(), e.getCause().getMessage());
        }
        ProblemDetail p = ProblemDetail.forStatusAndDetail(status, e.getMessage());
        p.setProperty("code", code);
        return p;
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
