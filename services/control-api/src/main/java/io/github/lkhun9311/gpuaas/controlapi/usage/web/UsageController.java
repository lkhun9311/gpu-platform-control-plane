package io.github.lkhun9311.gpuaas.controlapi.usage.web;

import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.usage.Settlement;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageGap;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePuller;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.PullUsageUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.ReconcileUsageUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.RequestUsageQuery;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SettleUsageUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery;
import java.time.OffsetDateTime;
import java.util.List;
import org.springframework.format.annotation.DateTimeFormat;
import org.springframework.http.HttpStatus;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.security.core.annotation.AuthenticationPrincipal;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.ResponseStatus;
import org.springframework.web.bind.annotation.RestController;

/** The REST adapter for the usage use cases; it holds no rule, only routing and authorisation. */
@RestController
public class UsageController {

    private final TenantUsageQuery usage;
    private final ReconcileUsageUseCase reconciling;
    private final PullUsageUseCase pulling;
    private final RequestUsageQuery byRequest;
    private final SettleUsageUseCase settling;

    public UsageController(TenantUsageQuery usage, ReconcileUsageUseCase reconciling, PullUsageUseCase pulling,
            RequestUsageQuery byRequest, SettleUsageUseCase settling) {
        this.settling = settling;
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
        return byRequest.byRequest(null, requestId, entryId);
    }

    /** The same for one tenant, whose own people may ask; another tenant's use of the id is not in the answer. */
    @GetMapping("/api/v1/tenants/{tenant}/usage/requests")
    @PreAuthorize("@access.canReadUsage(authentication, #tenant)")
    public RequestUsageQuery.RequestUsage tenantRequest(@PathVariable String tenant, @RequestParam String requestId) {
        return byRequest.byRequest(tenant, requestId, null);
    }

    /** What a decision for this window could be made on. */
    @GetMapping("/api/v1/tenants/{tenant}/usage/gaps")
    @PreAuthorize("@access.canReadUsage(authentication, #tenant)")
    public List<UsageGap> gaps(@PathVariable String tenant,
            @RequestParam @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime from,
            @RequestParam @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime to) {
        return settling.gaps(tenant, from, to);
    }

    @GetMapping("/api/v1/tenants/{tenant}/usage/settlements")
    @PreAuthorize("@access.canReadUsage(authentication, #tenant)")
    public List<Settlement> settlements(@PathVariable String tenant,
            @RequestParam @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime from,
            @RequestParam @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime to) {
        return settling.settlements(tenant, from, to);
    }

    /** It changes what a tenant pays, so the tenant's own administrator may not. */
    @PostMapping("/api/v1/tenants/{tenant}/usage/settlements")
    @ResponseStatus(HttpStatus.CREATED)
    @PreAuthorize("@access.isAdmin(authentication)")
    public Settlement settle(@AuthenticationPrincipal Caller caller, @PathVariable String tenant,
            @RequestBody SettleUsageUseCase.Decision body) {
        return settling.settle(caller, tenant, body);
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
