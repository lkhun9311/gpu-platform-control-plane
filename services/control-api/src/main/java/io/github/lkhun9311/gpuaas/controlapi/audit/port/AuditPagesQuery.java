package io.github.lkhun9311.gpuaas.controlapi.audit.port;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.time.OffsetDateTime;
import java.util.List;

/** The audit log as people read it: newest first, a page at a time. */
public interface AuditPagesQuery {

    /** Who made a change, as far as a tenant is told. */
    enum ActorKind {
        /** The account that asks. */
        YOU,
        /** Another account that acted for this tenant. */
        MEMBER,
        /** The platform's, which is not of this tenant and is not named. */
        ADMINISTRATOR
    }

    /**
     * One change, in what a tenant may see of it.
     *
     * @param position its number in the tenant's own log, and the cursor
     * @param actor the account's id at its issuer, or null for an administrator
     * @param target the key's id or the deployment's name, or null when there is none to name
     * @param detail one sentence, or null
     */
    record TenantEntry(long position, OffsetDateTime at, String action, ActorKind actorKind, String actor, String target,
            String detail) {}

    /** @param next the {@code before} of the following page, or null at the end of the log */
    record TenantPage(List<TenantEntry> entries, Long next) {}

    /** @param next the {@code before} of the following page, or null at the end of the log */
    record Page(List<AuditLog.Entry> entries, Long next) {}

    /**
     * @param before only entries below this position, or null for the newest
     * @throws io.github.lkhun9311.gpuaas.controlapi.tenant.TenantNotFoundException when there is no such tenant
     * @throws io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException for a cursor or a limit out of range
     */
    TenantPage ofTenant(Caller caller, String tenant, Long before, int limit);

    /** @param before only entries below this id, or null for the newest */
    Page ofEveryone(Long before, int limit);
}
