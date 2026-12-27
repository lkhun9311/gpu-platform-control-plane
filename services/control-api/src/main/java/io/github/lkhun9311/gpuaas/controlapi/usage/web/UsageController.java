package io.github.lkhun9311.gpuaas.controlapi.usage.web;

import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePuller;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.PullUsageUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.ReconcileUsageUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.RequestUsageQuery;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery;
import java.time.OffsetDateTime;
import org.springframework.format.annotation.DateTimeFormat;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;

/** The REST adapter for the usage use cases; it holds no rule, only routing and authorisation. */
@RestController
public class UsageController {

    private final TenantUsageQuery usage;
    private final ReconcileUsageUseCase reconciling;
    private final PullUsageUseCase pulling;
    private final RequestUsageQuery byRequest;

    public UsageController(TenantUsageQuery usage, ReconcileUsageUseCase reconciling, PullUsageUseCase pulling,
            RequestUsageQuery byRequest) {
        this.usage = usage;
        this.reconciling = reconciling;
        this.pulling = pulling;
        this.byRequest = byRequest;
    }

    @GetMapping("/api/v1/tenants/{tenant}/usage")
    @PreAuthorize("@access.canReadUsage(authentication, #tenant)")
    public TenantUsageQuery.TenantUsage usage(@PathVariable String tenant,
            @RequestParam(required = false) @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime from,
            @RequestParam(required = false) @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime to) {
        return usage.usage(tenant, from, to);
    }

    /** The id is a parameter and not a path segment, because a caller may have put any character in it. */
    @GetMapping("/api/v1/usage/requests")
    @PreAuthorize("@access.isAdmin(authentication)")
    public RequestUsageQuery.RequestUsage request(@RequestParam String requestId,
            @RequestParam(required = false) String entryId) {
        return byRequest.byRequest(requestId, entryId);
    }

    @PostMapping("/api/v1/usage/sources/{source}/pull")
    @PreAuthorize("@access.isAdmin(authentication)")
    public UsagePuller.Pass pull(@PathVariable String source) {
        return pulling.pull(source);
    }

    @GetMapping("/api/v1/usage/reconciliation")
    @PreAuthorize("@access.isAdmin(authentication)")
    public ReconcileUsageUseCase.Reconciliation reconcile(@RequestParam String source,
            @RequestParam(required = false) @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime from,
            @RequestParam(required = false) @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime to) {
        return reconciling.reconcile(source, from, to);
    }
}
