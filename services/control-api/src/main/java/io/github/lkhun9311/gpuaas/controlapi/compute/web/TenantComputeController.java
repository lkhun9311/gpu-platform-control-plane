package io.github.lkhun9311.gpuaas.controlapi.compute.web;

import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantComputeQuery;
import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import jakarta.servlet.http.HttpServletRequest;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.RestController;

/** The REST adapter for a tenant's training jobs, queues and quota; the namespace is looked up and never asked for. */
@RestController
public class TenantComputeController {

    private final TenantComputeQuery compute;

    public TenantComputeController(TenantComputeQuery compute) {
        this.compute = compute;
    }

    @GetMapping("/api/v1/tenants/{tenant}/training-jobs")
    @PreAuthorize("@access.canReadCompute(authentication, #tenant)")
    public TenantComputeQuery.TrainingJobList trainingJobs(@PathVariable String tenant, HttpServletRequest request) {
        refuseParameters(request);
        return compute.trainingJobs(tenant);
    }

    @GetMapping("/api/v1/tenants/{tenant}/queues")
    @PreAuthorize("@access.canReadCompute(authentication, #tenant)")
    public TenantComputeQuery.TenantQueueList queues(@PathVariable String tenant, HttpServletRequest request) {
        refuseParameters(request);
        return compute.queues(tenant);
    }

    @GetMapping("/api/v1/tenants/{tenant}/quota")
    @PreAuthorize("@access.canReadCompute(authentication, #tenant)")
    public TenantComputeQuery.TenantQuota quota(@PathVariable String tenant, HttpServletRequest request) {
        refuseParameters(request);
        return compute.quota(tenant);
    }

    /** Dropped without a word, a filter somebody typed would read as if it had been applied. */
    private static void refuseParameters(HttpServletRequest request) {
        if (!request.getParameterMap().isEmpty()) {
            throw new InvalidRequestException("this read takes no parameters");
        }
    }
}
