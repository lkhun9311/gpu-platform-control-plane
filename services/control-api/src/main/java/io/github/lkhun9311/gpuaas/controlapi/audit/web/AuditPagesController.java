package io.github.lkhun9311.gpuaas.controlapi.audit.web;

import io.github.lkhun9311.gpuaas.controlapi.audit.port.AuditPagesQuery;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.security.core.annotation.AuthenticationPrincipal;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;

/** The REST adapter for reading the audit log from its newest entry back. */
@RestController
public class AuditPagesController {

    private final AuditPagesQuery audit;

    public AuditPagesController(AuditPagesQuery audit) {
        this.audit = audit;
    }

    @GetMapping("/api/v1/tenants/{tenant}/audit")
    @PreAuthorize("@access.canReadTenantAudit(authentication, #tenant)")
    public AuditPagesQuery.TenantPage ofTenant(@AuthenticationPrincipal Caller caller, @PathVariable String tenant,
            @RequestParam(required = false) Long before, @RequestParam(defaultValue = "50") int limit) {
        return audit.ofTenant(caller, tenant, before, limit);
    }

    @GetMapping("/api/v1/audit/recent")
    @PreAuthorize("@access.canReadAudit(authentication)")
    public AuditPagesQuery.Page ofEveryone(@RequestParam(required = false) Long before,
            @RequestParam(defaultValue = "50") int limit) {
        return audit.ofEveryone(before, limit);
    }
}
