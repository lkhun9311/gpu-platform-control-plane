package io.github.lkhun9311.gpuaas.controlapi.audit;

import java.util.List;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;

/** The audit log is admin-only: it names every actor, and a tenant's own changes are visible in its key listing. */
@RestController
public class AuditController {

    private static final int MAX_LIMIT = 1000;

    private final AuditLog audit;

    public AuditController(AuditLog audit) {
        this.audit = audit;
    }

    @GetMapping("/api/v1/audit")
    @PreAuthorize("@access.canReadAudit(authentication)")
    public List<AuditLog.Entry> list(
            @RequestParam(required = false) String tenant,
            @RequestParam(defaultValue = "0") long after,
            @RequestParam(defaultValue = "100") int limit) {
        if (limit < 1 || limit > MAX_LIMIT) {
            throw new IllegalArgumentException("limit must be from 1 to " + MAX_LIMIT);
        }
        return audit.list(tenant, after, limit);
    }
}
