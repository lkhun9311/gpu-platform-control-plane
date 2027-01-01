package io.github.lkhun9311.gpuaas.controlapi.web;

import io.github.lkhun9311.gpuaas.controlapi.audit.port.AuditPagesQuery;
import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantComputeQuery;
import io.github.lkhun9311.gpuaas.controlapi.key.ApiKey;
import io.github.lkhun9311.gpuaas.controlapi.key.web.ApiKeyController;
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantDeploymentsQuery;
import io.github.lkhun9311.gpuaas.controlapi.security.Access;
import io.github.lkhun9311.gpuaas.controlapi.security.web.MeController;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import io.github.lkhun9311.gpuaas.controlapi.tenant.port.TenantBudgetUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.Settlement;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageGap;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.RequestUsageQuery;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery;
import java.math.BigDecimal;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.UUID;
import org.springframework.core.MethodParameter;
import org.springframework.http.MediaType;
import org.springframework.http.converter.HttpMessageConverter;
import org.springframework.http.server.ServerHttpRequest;
import org.springframework.http.server.ServerHttpResponse;
import org.springframework.security.core.context.SecurityContextHolder;
import org.springframework.web.bind.annotation.RestController;
import org.springframework.web.bind.annotation.RestControllerAdvice;
import org.springframework.web.servlet.mvc.method.annotation.ResponseBodyAdvice;

/**
 * The one place that decides what a tenant's people get of a REST answer.
 *
 * <p>Controllers answer what is kept, and the platform's own callers get that unchanged.
 * For anyone else an answer is made anew from named fields, so a field added to a record later reaches a tenant only
 * after somebody names it here.
 * An answer of a type that is not listed is an error and never sent, so a new route has to be decided about first.
 *
 * <p>Each type below has a subset of the fields of the one it stands for, so openapi.json describes both.
 */
@RestControllerAdvice
public class TenantAnswers implements ResponseBodyAdvice<Object> {

    record OwnTenant(String id, String displayName, OffsetDateTime createdAt) {}

    record OwnKey(UUID id, String tenantId, String keyPrefix, List<String> scopes, int version, String status,
            OffsetDateTime createdAt, OffsetDateTime revokedAt) {}

    record OwnKeyChange(OwnKey key, String secret, boolean published) {}

    record OwnEntry(String entryId, String tenant, String model, int status, String outcome, String cutShort,
            String accuracy, long inputTokens, long outputTokens, BigDecimal costUsd, OffsetDateTime startedAt,
            OffsetDateTime endedAt, String traceId, Long cachedInputTokens) {}

    /** An id nobody used and one that only others used give the same answer, because it names no other tenant's part. */
    record OwnRequest(String requestId, List<OwnEntry> entries, boolean truncated) {}

    /** The tenant needs the span its totals may be short in; which gateway it was is the platform's. */
    record OwnGap(OffsetDateTime from, OffsetDateTime to) {}

    /** @param uncountedRequests null when the decision was on a gap */
    record OwnSettlement(String tenant, OffsetDateTime from, OffsetDateTime to, Long uncountedRequests,
            BigDecimal adjustment, String unit, OffsetDateTime settledAt) {}

    private final Access access;

    public TenantAnswers(Access access) {
        this.access = access;
    }

    /** This service's own controllers only, because a refusal and the served spec are the same for everyone. */
    @Override
    public boolean supports(MethodParameter method, Class<? extends HttpMessageConverter<?>> converter) {
        Class<?> controller = method.getContainingClass();
        return controller.isAnnotationPresent(RestController.class)
                && controller.getPackageName().startsWith("io.github.lkhun9311.gpuaas.controlapi.");
    }

    @Override
    public Object beforeBodyWrite(Object body, MethodParameter method, MediaType type,
            Class<? extends HttpMessageConverter<?>> converter, ServerHttpRequest request, ServerHttpResponse response) {
        return access.readsAsThePlatform(SecurityContextHolder.getContext().getAuthentication()) ? body : forTenant(body);
    }

    static Object forTenant(Object body) {
        return switch (body) {
            // An array, because the converter writes a list's elements as the type the controller declared.
            case List<?> rows -> rows.stream().map(TenantAnswers::forTenant).toArray();
            case TenantService.Tenant t -> new OwnTenant(t.id(), t.displayName(), t.createdAt());
            case ApiKey k -> key(k);
            case ApiKeyController.KeyChange c -> new OwnKeyChange(key(c.key()), c.secret(), c.published());
            case RequestUsageQuery.RequestUsage u -> new OwnRequest(u.requestId(),
                    u.entries().stream().map(TenantAnswers::entry).toList(), u.truncated());
            case UsageGap g -> new OwnGap(g.from(), g.to());
            case Settlement s -> new OwnSettlement(s.tenant(), s.from(), s.to(), s.uncountedRequests(), s.adjustment(),
                    s.unit(), s.settledAt());
            // These are made field by field for the tenant where they are read, so they go out as they are.
            case TenantUsageQuery.TenantUsage u -> u;
            case TenantBudgetUseCase.Budget b -> b;
            case AuditPagesQuery.TenantPage p -> p;
            case TenantDeploymentsQuery.TenantDeploymentList l -> l;
            case TenantComputeQuery.TrainingJobList l -> l;
            case TenantComputeQuery.TenantQueueList l -> l;
            case TenantComputeQuery.TenantQuota q -> q;
            case MeController.Me m -> m;
            case null, default -> throw new IllegalStateException("nobody decided what a tenant gets of "
                    + (body == null ? "an empty answer" : body.getClass().getName()));
        };
    }

    private static OwnKey key(ApiKey k) {
        return new OwnKey(k.id(), k.tenantId(), k.keyPrefix(), k.scopes(), k.version(), k.status(), k.createdAt(),
                k.revokedAt());
    }

    private static OwnEntry entry(RequestUsageQuery.Entry e) {
        return new OwnEntry(e.entryId(), e.tenant(), e.model(), e.status(), e.outcome(), e.cutShort(), e.accuracy(),
                e.inputTokens(), e.outputTokens(), e.costUsd(), e.startedAt(), e.endedAt(), e.traceId(),
                e.cachedInputTokens());
    }
}
