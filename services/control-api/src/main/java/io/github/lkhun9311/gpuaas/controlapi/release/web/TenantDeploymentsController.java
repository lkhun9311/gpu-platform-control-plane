package io.github.lkhun9311.gpuaas.controlapi.release.web;

import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantDeploymentsQuery;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.RestController;

/** The REST adapter for a tenant's deployments; the tenant's namespace is looked up and never asked for. */
@RestController
public class TenantDeploymentsController {

    private final TenantDeploymentsQuery deployments;

    public TenantDeploymentsController(TenantDeploymentsQuery deployments) {
        this.deployments = deployments;
    }

    @GetMapping("/api/v1/tenants/{tenant}/deployments")
    @PreAuthorize("@access.canReadDeployments(authentication, #tenant)")
    public TenantDeploymentsQuery.TenantDeploymentList ofTenant(@PathVariable String tenant) {
        return deployments.ofTenant(tenant);
    }
}
